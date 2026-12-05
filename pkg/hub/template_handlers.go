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
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
)

// SignedURLExpiry is the duration signed URLs are valid for.
const SignedURLExpiry = 15 * time.Minute

// isValidTemplateScope reports whether scope is an accepted template scope.
// An empty scope is valid: callers default it (to "global" for create, to
// "project" for clone). Any other value — including removed legacy scope
// names — is rejected outright rather than stored as-is.
func isValidTemplateScope(scope string) bool {
	switch scope {
	case "", store.TemplateScopeGlobal, store.TemplateScopeProject, store.TemplateScopeUser:
		return true
	default:
		return false
	}
}

// CreateTemplateRequest is the request body for creating a template.
type CreateTemplateRequest struct {
	Name         string              `json:"name"`
	Slug         string              `json:"slug,omitempty"`
	DisplayName  string              `json:"displayName,omitempty"`
	Description  string              `json:"description,omitempty"`
	Harness      string              `json:"harness,omitempty"`
	Scope        string              `json:"scope"`
	ScopeID      string              `json:"scopeId,omitempty"`
	ProjectID    string              `json:"projectId,omitempty"` // Deprecated: use ScopeID
	BaseTemplate string              `json:"baseTemplate,omitempty"`
	Files        []FileUploadRequest `json:"files,omitempty"`

	// Config and Image are not settable (ptone/scion#4223); they are
	// decoded only so a body that carries them is refused
	// (refuseTemplateConfigFields).
	Config json.RawMessage `json:"config,omitempty"`
	Image  json.RawMessage `json:"image,omitempty"`
}

// UpdateTemplateRequest is the request body of a template PUT. A PUT
// replaces only the template's metadata; every other field keeps its stored
// value (ptone/scion#4223). Content and what is derived from it change only
// through the upload/finalize and file APIs.
type UpdateTemplateRequest struct {
	Name        string `json:"name"`
	Slug        string `json:"slug,omitempty"`
	DisplayName string `json:"displayName,omitempty"`
	Description string `json:"description,omitempty"`

	// Config and Image are refused, as on create.
	Config json.RawMessage `json:"config,omitempty"`
	Image  json.RawMessage `json:"image,omitempty"`
}

// Error codes for template fields the API no longer writes
// (ptone/scion#4223).
const (
	ErrCodeTemplateConfigInFile      = "template_config_in_file"
	ErrCodeTemplateImageNotSupported = "template_image_not_supported"
	templateConfigInFileMessage      = "template config is not settable through the API; set it in scion-agent.yaml"
	templateImageNotSupportedMessage = "template image is not settable through the API; image comes from the harness-config or settings"
)

// carriesJSONValue reports whether a decoded body field holds a value: it is
// present and not null. An empty string counts as absent, so a client that
// round-trips a template's empty "image" is not refused.
func carriesJSONValue(raw json.RawMessage) bool {
	v := bytes.TrimSpace(raw)
	return len(v) > 0 && !bytes.Equal(v, []byte("null")) && !bytes.Equal(v, []byte(`""`))
}

// refuseTemplateConfigFields writes a 400 and returns true when a template
// create or PUT body carries config or image (ptone/scion#4223). A
// template's job config comes from its scion-agent.yaml; its image from the
// harness-config or settings.
func refuseTemplateConfigFields(w http.ResponseWriter, config, image json.RawMessage) bool {
	if carriesJSONValue(config) {
		writeError(w, http.StatusBadRequest, ErrCodeTemplateConfigInFile, templateConfigInFileMessage, nil)
		return true
	}
	if carriesJSONValue(image) {
		writeError(w, http.StatusBadRequest, ErrCodeTemplateImageNotSupported, templateImageNotSupportedMessage, nil)
		return true
	}
	return false
}

// applyTemplateMetadataUpdate returns a copy of existing with req's metadata
// (name, slug, display name, description) applied and UpdatedBy set. Every
// other field, including the derived, content, storage, scope, ownership,
// inheritance and provenance fields, keeps its stored value.
func applyTemplateMetadataUpdate(existing *store.Template, req *UpdateTemplateRequest, updatedBy string) store.Template {
	updated := *existing
	updated.Name = req.Name
	updated.Slug = req.Slug
	updated.DisplayName = req.DisplayName
	updated.Description = req.Description
	updated.UpdatedBy = updatedBy
	return updated
}

// FileUploadRequest describes a file to upload.
type FileUploadRequest struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// CreateTemplateResponse is the response for template creation.
type CreateTemplateResponse struct {
	Template    *store.Template `json:"template"`
	UploadURLs  []UploadURLInfo `json:"uploadUrls,omitempty"`
	ManifestURL string          `json:"manifestUrl,omitempty"`
	// UploadID names the staging directory the upload URLs write to. A
	// client may send it back in the finalize request (ptone/scion#4221).
	UploadID string `json:"uploadId,omitempty"`
}

type ListTemplatesResponse struct {
	Templates  []TemplateWithCapabilities `json:"templates"`
	NextCursor string                     `json:"nextCursor,omitempty"`
	TotalCount int                        `json:"totalCount"`
	// TotalCountApproximate marks TotalCount as a lower bound rather than an
	// exact count (ptone/scion#1916 follow-up, C3): set when the hub-wide
	// candidate pool crossed authorizedListMaxCandidates before the count
	// scan finished. Never affects Templates or NextCursor, which are always
	// exactly the caller's authorized page regardless of this flag.
	TotalCountApproximate bool          `json:"totalCountApproximate,omitempty"`
	Capabilities          *Capabilities `json:"_capabilities,omitempty"`
}

// UploadURLInfo contains a signed URL for uploading a file.
type UploadURLInfo struct {
	Path    string            `json:"path"`
	URL     string            `json:"url"`
	Method  string            `json:"method"`
	Headers map[string]string `json:"headers,omitempty"`
	Expires time.Time         `json:"expires"`
}

// UploadRequest is the request body for requesting upload URLs.
type UploadRequest struct {
	Files []FileUploadRequest `json:"files"`
}

// UploadResponse is the response containing signed upload URLs.
type UploadResponse struct {
	UploadURLs  []UploadURLInfo `json:"uploadUrls"`
	ManifestURL string          `json:"manifestUrl,omitempty"`
	// UploadID names the staging directory a template's or harness-config's
	// upload URLs write to; a client may send it back in the finalize
	// request (ptone/scion#4221, ptone/scion#4219). Empty for resources that
	// do not stage uploads.
	UploadID string `json:"uploadId,omitempty"`
}

// FinalizeRequest is the request body for finalizing a template upload.
type FinalizeRequest struct {
	Manifest *TemplateManifest `json:"manifest"`
	// ExpectedContentHash, when set, is the template content hash the
	// client diffed its upload against. Finalize commits only if the
	// template still has that hash and otherwise answers 409
	// template_conflict (ptone/scion#4221). Clients that omit it get the
	// same check against the hash the hub read when the finalize request
	// arrived.
	ExpectedContentHash string `json:"expectedContentHash,omitempty"`
	// UploadID, when set, is the uploadId of the upload response whose
	// staged files this finalize commits. Clients that omit it are served
	// by matching staged files to the manifest by hash (ptone/scion#4221).
	UploadID string `json:"uploadId,omitempty"`
}

// TemplateManifest is the manifest of uploaded template files.
//
// Files is the complete file list (mirror semantics): finalize deletes the
// storage objects of files the template listed before but Files does not.
// Harness is ignored: the hub derives the template's harness from its
// scion-agent.yaml (ptone/scion#4217). It stays in the wire format for
// compatibility with existing clients.
type TemplateManifest struct {
	Version string               `json:"version"`
	Harness string               `json:"harness,omitempty"` // ignored; see above
	Files   []store.TemplateFile `json:"files"`
}

// DownloadResponse contains signed URLs for downloading template files.
type DownloadResponse struct {
	ManifestURL string            `json:"manifestUrl,omitempty"`
	Files       []DownloadURLInfo `json:"files"`
	Expires     time.Time         `json:"expires"`
	// ContentHash is the content hash of the template or harness-config
	// row the URLs were signed from, so a client can cache the files under
	// the hash they really have (ptone/scion#4221, ptone/scion#4219). Set
	// for templates and harness-configs.
	ContentHash string `json:"contentHash,omitempty"`
}

// DownloadURLInfo contains info for downloading a file.
type DownloadURLInfo struct {
	Path string `json:"path"`
	URL  string `json:"url"`
	Size int64  `json:"size"`
	Hash string `json:"hash,omitempty"`
	// Mode is the file's normalised mode, "0755" (executable) or "0644",
	// so a client can write the file with its executable bit
	// (ptone/scion#5652). Hubs before that do not send it; clients treat
	// a missing mode as "0644".
	Mode string `json:"mode,omitempty"`
}

// CloneTemplateRequest is the request for cloning a template.
type CloneTemplateRequest struct {
	Name      string `json:"name"`
	Scope     string `json:"scope"`
	ScopeID   string `json:"scopeId,omitempty"`
	ProjectID string `json:"projectId,omitempty"` // Deprecated
}

// handleTemplatesV2 handles the /api/v1/templates endpoint with storage support.
func (s *Server) handleTemplatesV2(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.listTemplatesV2(w, r)
	case http.MethodPost:
		s.createTemplateV2(w, r)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

// legacyResourceScope is the retired name for what is now the "project"
// resource scope (templates, harness configs, skills, and any other
// file-based resource organized by scope).
const legacyResourceScope = "grove"

// canonicalResourceScope maps the legacy scope name to "project"; other
// values are returned unchanged. listTemplatesV2 applies it once, before the
// scope drives the switch or the store filter. Create and clone handlers
// reject the legacy name instead of normalizing it.
func canonicalResourceScope(scope string) string {
	if scope == legacyResourceScope {
		return "project"
	}
	return scope
}

// listTemplatesV2 lists templates with extended filtering.
func (s *Server) listTemplatesV2(w http.ResponseWriter, r *http.Request) {
	if !checkAgentReadScope(w, r) {
		return
	}
	ctx, query := r.Context(), r.URL.Query()
	rawScopeID := query.Get("scopeId")
	filter := store.TemplateFilter{Name: query.Get("name"), Scope: query.Get("scope"), ScopeID: rawScopeID, ProjectID: query.Get("projectId"), Harness: query.Get("harness"), Status: query.Get("status"), Search: query.Get("search")}
	// Normalize a legacy scope name to its canonical form before it drives
	// the scope switch below or the store filter (ptone/scion#1977).
	filter.Scope = canonicalResourceScope(filter.Scope)
	if filter.Status == "" {
		filter.Status = store.TemplateStatusActive
	}

	// An agent delegated credential lists project-scoped templates only, with
	// its scope from the delegated list arm (.design/agent-delegation.md
	// §11.8). It is not a user: scope=user lists nothing for it.
	if d, ok := GetIdentityFromContext(ctx).(*DelegatedAgentIdentity); ok && d != nil {
		s.listTemplatesDelegated(w, r, d, filter)
		return
	}

	// When listing without explicit scope, include user-scoped templates
	// for the authenticated user in the resolution results.
	switch filter.Scope {
	case "":
		if userIdent := GetUserIdentityFromContext(ctx); userIdent != nil {
			filter.UserID = userIdent.ID()
		}
	case store.TemplateScopeUser:
		// When listing user-scoped templates, always force ScopeID to the
		// authenticated user's ID to prevent cross-user template enumeration.
		userIdent := GetUserIdentityFromContext(ctx)
		if userIdent == nil {
			Unauthorized(w)
			return
		}
		filter.ScopeID = userIdent.ID()
	}

	limit, err := parseAuthorizedListLimit(query.Get("limit"))
	if err != nil {
		BadRequest(w, err.Error())
		return
	}
	identity, cursor := GetIdentityFromContext(ctx), query.Get("cursor")
	cursorBinding := scopedCursorBinding("templates", filter, identity)
	accessScope, err := s.resolveCatalogListScope(ctx, identity, "template", "template.list", "template.read")
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	filter.AccessScope = accessScope
	result, err := listScopedDirect(
		ctx, cursor, limit, cursorBinding, s.listCursorSealer,
		func(ctx context.Context, opts store.ListOptions) (*store.ListResult[store.Template], error) {
			return s.store.ListTemplates(ctx, filter, opts)
		},
	)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	items, nextCursor, totalCount, totalApprox := result.Items, result.NextCursor, result.TotalCount, result.TotalCountApproximate
	templates := make([]TemplateWithCapabilities, 0, len(items))
	if identity == nil {
		for i := range items {
			templates = append(templates, TemplateWithCapabilities{Template: items[i]})
		}
	} else {
		resources := make([]Resource, len(items))
		for i := range items {
			resources[i] = templateResource(&items[i])
		}
		for i, cap := range s.authzService.ComputeCapabilitiesBatch(ctx, identity, resources, "template") {
			templates = append(templates, TemplateWithCapabilities{Template: items[i], Cap: cap})
		}
	}
	var scopeCap *Capabilities
	if identity != nil {
		scopeCap = s.templateListCapabilities(ctx, filter.Scope, rawScopeID, filter.ProjectID)
	}
	writeJSON(w, http.StatusOK, ListTemplatesResponse{Templates: templates, NextCursor: nextCursor, TotalCount: totalCount, TotalCountApproximate: totalApprox, Capabilities: scopeCap})
}

// templateListCapabilities returns the list-level capabilities for a templates
// list request. "create" is reported when the caller can create a template in
// at least one scope the request covers: any scope when no scope filter is
// given, otherwise only the filtered scope (and, for project and user scopes,
// the filtered scopeId/projectId when one is set). Each scope is checked the
// same way createTemplateV2 authorizes a create in it, including
// template.create_global for global scope. Listing is not reported as a
// capability: a 200 response already means the caller may list.
func (s *Server) templateListCapabilities(ctx context.Context, scopeFilter, scopeIDFilter, projectIDFilter string) *Capabilities {
	scopes := []string{scopeFilter}
	if scopeFilter == "" {
		scopes = []string{store.TemplateScopeUser, store.TemplateScopeProject, store.TemplateScopeGlobal}
	}
	for _, scope := range scopes {
		if s.canCreateTemplateInScope(ctx, scope, scopeIDFilter, projectIDFilter) {
			return &Capabilities{Actions: []string{string(ActionCreate)}}
		}
	}
	return &Capabilities{Actions: []string{}}
}

// canCreateTemplateInScope reports whether the caller in ctx could create a
// template in scope, following the authorization branches of createTemplateV2.
func (s *Server) canCreateTemplateInScope(ctx context.Context, scope, scopeID, projectID string) bool {
	switch scope {
	case store.TemplateScopeUser:
		userIdent := GetUserIdentityFromContext(ctx)
		if userIdent == nil || isFederatedCaller(ctx) {
			return false
		}
		if scopeID != "" && scopeID != userIdent.ID() {
			return false
		}
		return s.authzService.CheckAccess(ctx, userIdent, templateUserScopeResource(userIdent), ActionCreate).Allowed
	case store.TemplateScopeGlobal:
		userIdent := GetUserIdentityFromContext(ctx)
		if userIdent == nil {
			return false
		}
		return s.authzService.CheckAccessWithEvidence(ctx, userIdent,
			templateScopeResource(store.TemplateScopeGlobal, ""),
			catalogWriteAction(permissions.ResourceTemplate, store.TemplateScopeGlobal, ActionCreate),
			hubCollectionEvidence("template.create_global")).Allowed
	case store.TemplateScopeProject:
		targetProjectID := scopeID
		if targetProjectID == "" {
			targetProjectID = projectID
		}
		if agentIdent := GetAgentIdentityFromContext(ctx); agentIdent != nil {
			own := agentIdent.ProjectID()
			if own == "" || (targetProjectID != "" && targetProjectID != own) {
				return false
			}
			return s.authzService.CheckAccess(ctx, agentIdent, templateScopeResource(store.TemplateScopeProject, own), ActionCreate).Allowed
		}
		userIdent := GetUserIdentityFromContext(ctx)
		if userIdent == nil {
			return false
		}
		if targetProjectID != "" {
			return s.authzService.CheckAccess(ctx, userIdent, templateScopeResource(store.TemplateScopeProject, targetProjectID), ActionCreate).Allowed
		}
		scopeRes, err := s.authzService.ResolveListScopes(ctx, userIdent, "template.create")
		if err != nil {
			return false
		}
		if scopeRes.Scopes.IsAll() {
			return s.authzService.CheckAccessWithEvidence(ctx, userIdent,
				templateScopeResource(store.TemplateScopeProject, ""),
				ActionCreate,
				projectCollectionEvidence("template.create", "_")).Allowed
		}
		for _, pid := range scopeRes.Scopes.ProjectIDs() {
			if s.authzService.CheckAccess(ctx, userIdent, templateScopeResource(store.TemplateScopeProject, pid), ActionCreate).Allowed {
				return true
			}
		}
	}
	return false
}

// createTemplateV2 creates a template with optional file upload URLs.
func (s *Server) createTemplateV2(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var req CreateTemplateRequest
	if !decodeJSONWithLimit(w, r, maxFileManifestBodySize, fileManifestTooLargeMsg, &req) {
		return
	}
	if refuseTemplateConfigFields(w, req.Config, req.Image) {
		return
	}

	// Validate required fields
	if req.Name == "" {
		ValidationError(w, "name is required", nil)
		return
	}
	if refuseNonComponentResourceName(w, req.Name) {
		return
	}
	if !isValidTemplateScope(req.Scope) {
		ValidationError(w, fmt.Sprintf("invalid scope %q: must be \"global\", \"project\" or \"user\"", req.Scope), nil)
		return
	}
	// Resolve scope ID
	scopeID := req.ScopeID
	if scopeID == "" && req.ProjectID != "" {
		scopeID = req.ProjectID
	}

	// SECURITY-GATE: require template.create permission before any mutation.
	// Scope-aware: project-scoped requests authorize against the project parent
	// so that project-level role bindings (owner/admin/member) grant access.
	//
	// User-scoped requests never authorize against a caller-supplied scopeID
	// at all: templateUserScopeResource takes the authenticated UserIdentity
	// directly rather than a bare string, so there is no request field this
	// gate could be tricked into authorizing against (e.g. another user's
	// ID) — an attacker-supplied scopeID is simply never consulted. scopeID
	// is still forced to the caller's own ID here, ahead of the redundant
	// forcing on the template record below, so the persisted record agrees
	// with what was authorized.
	createScope := req.Scope
	if createScope == "" {
		createScope = store.TemplateScopeGlobal
	}
	switch createScope {
	case store.TemplateScopeUser:
		userIdent := GetUserIdentityFromContext(ctx)
		if userIdent == nil {
			Unauthorized(w)
			return
		}
		if !requireProfileWriter(w, r) {
			return
		}
		scopeID = userIdent.ID()
		if !s.authorize(w, r, templateUserScopeResource(userIdent), ActionCreate) {
			return
		}
	case store.TemplateScopeGlobal:
		if !s.authorizeWithEvidence(w, r,
			templateScopeResource(store.TemplateScopeGlobal, ""),
			catalogWriteAction(permissions.ResourceTemplate, store.TemplateScopeGlobal, ActionCreate),
			hubCollectionEvidence("template.create_global")) {
			return
		}
	default:
		if !s.authorize(w, r, templateScopeResource(createScope, scopeID), ActionCreate) {
			return
		}
		if agentIdent := GetAgentIdentityFromContext(ctx); agentIdent != nil {
			if s.agentStandingForbidden(ctx, w, agentIdent.ID()) {
				return
			}
		}
	}

	// Generate slug from request or name — always sanitize caller-supplied
	// slugs through Slugify to prevent path-traversal via crafted values.
	slug := req.Slug
	if slug != "" {
		slug = api.Slugify(slug)
	}
	if slug == "" {
		slug = api.Slugify(req.Name)
	}
	if slug == "" {
		BadRequest(w, "invalid slug: name cannot be slugified")
		return
	}
	if s.refuseGlobalTemplateName(ctx, w, createScope, req.Name, slug) {
		return
	}

	if err := validateUploadFilePaths(req.Files); err != nil {
		if !writeInvalidFilePathError(w, err) {
			ValidationError(w, "files are invalid", nil)
		}
		return
	}

	// Create template record
	template := &store.Template{
		ID:           api.NewUUID(),
		Name:         req.Name,
		Slug:         slug,
		DisplayName:  req.DisplayName,
		Description:  req.Description,
		Harness:      req.Harness,
		Scope:        req.Scope,
		ScopeID:      scopeID,
		ProjectID:    scopeID, // Keep for backwards compat
		BaseTemplate: req.BaseTemplate,
		Status:       store.TemplateStatusPending, // Start as pending until files uploaded
	}

	if template.Scope == "" {
		template.Scope = store.TemplateScopeGlobal
	}

	// For user-scoped templates, always set the owner and scope ID from the
	// authenticated user. ScopeID is forced unconditionally to prevent callers
	// from injecting another user's ID. Global-scoped templates record
	// CreatedBy for audit without stamping OwnerID, so the owner relationship
	// confers no residual write authority on global catalog records.
	switch template.Scope {
	case store.TemplateScopeUser:
		userIdent := GetUserIdentityFromContext(ctx)
		if userIdent == nil {
			Unauthorized(w)
			return
		}
		template.OwnerID = userIdent.ID()
		template.CreatedBy = userIdent.ID()
		template.ScopeID = userIdent.ID()
	case store.TemplateScopeGlobal:
		if userIdent := GetUserIdentityFromContext(ctx); userIdent != nil {
			template.CreatedBy = userIdent.ID()
		}
	}

	// If no files provided, keep the template in 'pending' status so it
	// cannot be used for agent dispatch until files are uploaded via
	// "scion template sync". This prevents template_error failures when
	// agents are dispatched to file-less templates.
	// Templates with files are also created as 'pending' and promoted to
	// 'active' during finalize (handleTemplateFinalize).

	// New templates start in the blob layout, with a row-unique storage
	// path (ptone/scion#4221).
	storagePath := s.templateBlobStoragePath(template)
	template.StoragePath = storagePath
	template.Layout = store.TemplateLayoutBlobs

	// Get storage client if available
	stor := s.GetStorage()
	if stor != nil {
		template.StorageBucket = stor.Bucket()
		template.StorageURI = storage.StorageURIForPath(stor.Bucket(), storagePath)
	}

	// Refuse overwriting an app-managed template slug in the same project.
	if template.Scope == store.TemplateScopeProject && template.ScopeID != "" {
		if existing, err := s.store.GetTemplateBySlug(ctx, template.Slug, template.Scope, template.ScopeID); err == nil && existing != nil {
			if refuseAppManaged(w, existing.ManagedBy) {
				return
			}
		}
	}

	// Create the template record
	if err := s.store.CreateTemplate(ctx, template); err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	response := CreateTemplateResponse{
		Template: template,
	}

	// Generate staging upload URLs if files were specified and storage is
	// available. Finalize commits them.
	if len(req.Files) > 0 && stor != nil {
		uploadID := api.NewUUID()
		uploadURLs, err := s.generateTemplateUploadURLs(ctx, stor, template, req.Files, uploadID, s.requestBaseURL(r))
		if err == nil {
			response.UploadURLs = uploadURLs
			response.UploadID = uploadID
		}
	}

	writeJSON(w, http.StatusCreated, response)
}

// handleTemplateByIDV2 handles individual template operations with storage support.
func (s *Server) handleTemplateByIDV2(w http.ResponseWriter, r *http.Request) {
	// Extract template ID and action
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/templates/")
	if path == "" {
		NotFound(w, "Template")
		return
	}

	parts := strings.SplitN(path, "/", 2)
	templateID := parts[0]
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}

	// Handle actions
	switch action {
	case "":
		s.handleTemplateCRUD(w, r, templateID)
	case "upload":
		s.handleTemplateUpload(w, r, templateID)
	case "finalize":
		s.handleTemplateFinalize(w, r, templateID)
	case "download":
		s.handleTemplateDownload(w, r, templateID)
	case "clone":
		s.handleTemplateClone(w, r, templateID)
	case "validate":
		s.handleTemplateValidate(w, r, templateID)
	case "reimport":
		s.handleTemplateReimport(w, r, templateID)
	case "files":
		s.handleTemplateFiles(w, r, templateID, "")
	default:
		if strings.HasPrefix(action, "files/") {
			filePath := strings.TrimPrefix(action, "files/")
			s.handleTemplateFiles(w, r, templateID, filePath)
			return
		}
		NotFound(w, "Template action")
	}
}

// handleTemplateCRUD handles basic template CRUD operations.
func (s *Server) handleTemplateCRUD(w http.ResponseWriter, r *http.Request, id string) {
	switch r.Method {
	case http.MethodGet:
		s.getTemplateV2(w, r, id)
	case http.MethodPut:
		s.updateTemplateV2(w, r, id)
	case http.MethodPatch:
		s.patchTemplateV2(w, r, id)
	case http.MethodDelete:
		s.deleteTemplateV2(w, r, id)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodDelete)
	}
}

// getTemplateV2 retrieves a template with full metadata.
func (s *Server) getTemplateV2(w http.ResponseWriter, r *http.Request, id string) {
	if !checkAgentReadScope(w, r) {
		return
	}

	ctx := r.Context()
	template, err := s.store.GetTemplate(ctx, id)
	if err != nil {
		writeStoreErr(w, err, "Template")
		return
	}

	// SECURITY-GATE: authorize read access to this specific template.
	// The list endpoint filters via AuthorizeReadBatch; without this check
	// a caller could bypass list filtering by addressing the template by ID.
	// A denial reads as 404 (ptone/scion#1916), matching the skill fix: a
	// template a caller may not read must not be distinguishable from one
	// that does not exist.
	if !s.authorizeTemplateReadRoute(w, r, template, true) {
		return
	}

	resp := TemplateWithCapabilities{Template: *template}
	if identity := GetIdentityFromContext(ctx); identity != nil {
		resp.Cap = s.authzService.ComputeCapabilities(ctx, identity, templateResource(template))
	}

	writeJSON(w, http.StatusOK, resp)
}

// updateTemplateV2 replaces a template (upsert style).
func (s *Server) updateTemplateV2(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()

	existing, err := s.store.GetTemplate(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if refuseAppManaged(w, existing.ManagedBy) {
		return
	}

	if !requireTemplateProfileWriter(w, r, existing) {
		return
	}
	// SECURITY-GATE: authorize update access to this specific template.
	if !s.authorize(w, r, templateResource(existing), catalogWriteAction(permissions.ResourceTemplate, existing.Scope, ActionUpdate)) {
		return
	}

	var req UpdateTemplateRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "Invalid request body: "+err.Error())
		return
	}
	if refuseTemplateConfigFields(w, req.Config, req.Image) {
		return
	}
	if refuseNonComponentResourceName(w, req.Name) {
		return
	}

	// A PUT replaces only the metadata. Everything else keeps its stored
	// value (applyTemplateMetadataUpdate): identity, scope and ownership
	// (scope reparenting needs its own endpoint with dual-scope
	// authorization), the files and what is derived from them (managed by
	// the upload/finalize workflow), storage, inheritance, provenance and
	// the creation audit fields. UpdatedBy comes from the authenticated
	// caller; the deref is safe because authorize above returns false on a
	// nil identity.
	template := applyTemplateMetadataUpdate(existing, &req, GetIdentityFromContext(ctx).ID())
	if template.Slug == "" {
		template.Slug = api.Slugify(template.Name)
	}
	if (template.Slug != existing.Slug || template.Name != existing.Name) &&
		s.refuseGlobalTemplateName(ctx, w, template.Scope, template.Name, template.Slug) {
		return
	}

	if err := s.store.UpdateTemplate(ctx, &template); err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	writeJSON(w, http.StatusOK, template)
}

// patchTemplateV2 updates specific template fields.
func (s *Server) patchTemplateV2(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()

	existing, err := s.store.GetTemplate(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if refuseAppManaged(w, existing.ManagedBy) {
		return
	}

	if !requireTemplateProfileWriter(w, r, existing) {
		return
	}
	// SECURITY-GATE: authorize update access to this specific template.
	if !s.authorize(w, r, templateResource(existing), catalogWriteAction(permissions.ResourceTemplate, existing.Scope, ActionUpdate)) {
		return
	}

	priorSlug, priorName := existing.Slug, existing.Name
	if !applyResourceMetadataPatch(w, r, resourceMetadataFields{
		Name:        &existing.Name,
		Slug:        &existing.Slug,
		DisplayName: &existing.DisplayName,
		Description: &existing.Description,
	}) {
		return
	}
	if (existing.Slug != priorSlug || existing.Name != priorName) &&
		s.refuseGlobalTemplateName(ctx, w, existing.Scope, existing.Name, existing.Slug) {
		return
	}

	if err := s.store.UpdateTemplate(ctx, existing); err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	writeJSON(w, http.StatusOK, existing)
}

// deleteTemplateV2 deletes a template.
func (s *Server) deleteTemplateV2(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	query := r.URL.Query()

	deleteFiles := query.Get("deleteFiles") == "true"

	existing, err := s.store.GetTemplate(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if refuseAppManaged(w, existing.ManagedBy) {
		return
	}

	if !requireTemplateProfileWriter(w, r, existing) {
		return
	}

	// Authorize: check source scope for ActionDelete
	switch existing.Scope {
	case store.TemplateScopeGlobal:
		userIdent := GetUserIdentityFromContext(ctx)
		if userIdent == nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "Authentication required", nil)
			return
		}
		decision := s.authzService.CheckAccess(ctx, userIdent, templateResource(existing),
			catalogWriteAction(permissions.ResourceTemplate, existing.Scope, ActionDelete))
		if !decision.Allowed {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "You do not have permission to delete global resources", nil)
			return
		}
	case store.TemplateScopeProject:
		if agentIdent := GetAgentIdentityFromContext(ctx); agentIdent != nil {
			if !agentIdent.HasScope(ScopeAgentCreate) {
				writeError(w, http.StatusForbidden, ErrCodeForbidden, "Missing required scope", nil)
				return
			}
			if existing.ScopeID != agentIdent.ProjectID() {
				writeError(w, http.StatusForbidden, ErrCodeForbidden, "Agents can only manage resources within their own project", nil)
				return
			}
		} else if userIdent := GetUserIdentityFromContext(ctx); userIdent != nil {
			decision := s.authzService.CheckAccess(ctx, userIdent,
				templateScopeResource(store.TemplateScopeProject, existing.ScopeID), ActionDelete)
			if !decision.Allowed {
				writeError(w, http.StatusForbidden, ErrCodeForbidden, "You do not have permission to delete resources in this project", nil)
				return
			}
		} else {
			writeError(w, http.StatusUnauthorized, "unauthorized", "Authentication required", nil)
			return
		}
	case store.TemplateScopeUser:
		userIdent := GetUserIdentityFromContext(ctx)
		if userIdent == nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "Authentication required", nil)
			return
		}
		if existing.OwnerID != userIdent.ID() && existing.ScopeID != userIdent.ID() {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "You can only delete your own user-scoped templates", nil)
			return
		}
		// The record is the caller's own, so the check runs on the caller's
		// user scope: a user access token needs template:delete on a hub
		// boundary.
		userRecord := templateUserScopeResource(userIdent)
		userRecord.ID = existing.ID
		if !s.authzService.CheckAccess(ctx, userIdent, userRecord, ActionDelete).Allowed {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "You do not have permission to delete templates in your user scope", nil)
			return
		}
	}

	// If deleteFiles is true and we have storage, delete the files
	if deleteFiles && existing.StoragePath != "" {
		if stor := s.GetStorage(); stor != nil {
			if err := s.deleteTemplateStorage(ctx, stor, existing); err != nil {
				slog.Warn("failed to delete template files", "template_id", id, "storage_path", existing.StoragePath, "error", err)
			}
		}
	}

	// Delete from database
	if err := s.store.DeleteTemplate(ctx, id); err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// handleTemplateUpload handles requests for upload URLs.
func (s *Server) handleTemplateUpload(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()

	template, err := s.store.GetTemplate(ctx, id)
	if err != nil {
		writeStoreErr(w, err, "Template")
		return
	}
	if refuseAppManaged(w, template.ManagedBy) {
		return
	}

	if !requireTemplateProfileWriter(w, r, template) {
		return
	}

	// SECURITY-GATE: authorize update access to this template (upload mutates content).
	if !s.authorize(w, r, templateResource(template), catalogWriteAction(permissions.ResourceTemplate, template.Scope, ActionUpdate)) {
		return
	}
	if agentIdent := GetAgentIdentityFromContext(ctx); agentIdent != nil {
		if s.agentStandingForbidden(ctx, w, agentIdent.ID()) {
			return
		}
	}

	stor := s.GetStorage()
	if stor == nil {
		RuntimeError(w, "Storage not configured")
		return
	}

	var req UploadRequest
	if !decodeJSONWithLimit(w, r, maxFileManifestBodySize, fileManifestTooLargeMsg, &req) {
		return
	}

	if len(req.Files) == 0 {
		ValidationError(w, "at least one file is required", nil)
		return
	}

	// Check that template has a valid storage path
	if template.StoragePath == "" {
		RuntimeError(w, "Template storage path not configured (template ID: "+id+", scope: "+template.Scope+", scopeID: "+template.ScopeID+")")
		return
	}

	// Upload URLs stage the files under a fresh upload ID; finalize hashes
	// them and commits (ptone/scion#4221). Local-storage URLs point at the
	// hub's raw file endpoint with ?uploadId=, which stages only.
	uploadID := api.NewUUID()
	uploadURLs, err := s.generateTemplateUploadURLs(ctx, stor, template, req.Files, uploadID, s.requestBaseURL(r))
	if err != nil {
		if writeInvalidFilePathError(w, err) {
			return
		}
		slog.ErrorContext(ctx, "template upload URLs failed", "template_id", id, "error", upstreamText(err.Error()))
		RuntimeError(w, "Failed to generate upload URLs")
		return
	}
	if len(uploadURLs) == 0 && len(req.Files) > 0 {
		RuntimeError(w, "Failed to generate upload URLs")
		return
	}

	response := UploadResponse{
		UploadURLs: uploadURLs,
		UploadID:   uploadID,
	}

	writeJSON(w, http.StatusOK, response)
}

// handleTemplateFinalize finalizes a template after file upload.
func (s *Server) handleTemplateFinalize(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()

	template, err := s.store.GetTemplate(ctx, id)
	if err != nil {
		writeStoreErr(w, err, "Template")
		return
	}
	if refuseAppManaged(w, template.ManagedBy) {
		return
	}

	if !requireTemplateProfileWriter(w, r, template) {
		return
	}

	// SECURITY-GATE: authorize update access to this template (finalize mutates state).
	if !s.authorize(w, r, templateResource(template), catalogWriteAction(permissions.ResourceTemplate, template.Scope, ActionUpdate)) {
		return
	}

	stor := s.GetStorage()
	if stor == nil {
		RuntimeError(w, "Storage not configured")
		return
	}

	var req FinalizeRequest
	if !decodeJSONWithLimit(w, r, maxFileManifestBodySize, fileManifestTooLargeMsg, &req) {
		return
	}

	if req.Manifest == nil || len(req.Manifest.Files) == 0 {
		ValidationError(w, "manifest with files is required", nil)
		return
	}

	if req.UploadID != "" && !validTemplateUploadID(req.UploadID) {
		ValidationError(w, "uploadId is invalid", map[string]interface{}{"field": "uploadId"})
		return
	}

	// Commit the manifest and mark the template active. The commit hashes
	// the staged uploads and moves them into blobs (400 on a hash mismatch,
	// "file not found" when a file was neither staged nor already stored),
	// re-derives the index from the new scion-agent.yaml and refuses an
	// unusable bundled harness-config (422) before the row is updated.
	// Every finalize client (`scion templates sync/push`, its retry, and the
	// agent-start updateHubTemplate path) sends the full manifest.
	template.Status = store.TemplateStatusActive
	if err := s.commitTemplateFiles(ctx, template, req.Manifest.Files, commitOpts{
		expectedContentHash: req.ExpectedContentHash,
		fromStaging:         true,
		uploadID:            req.UploadID,
	}); err != nil {
		writeTemplateCommitError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, template)
}

// handleTemplateDownload returns signed URLs for downloading template files.
func (s *Server) handleTemplateDownload(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}
	if !checkAgentReadScope(w, r) {
		return
	}

	ctx := r.Context()

	template, err := s.store.GetTemplate(ctx, id)
	if err != nil {
		writeStoreErr(w, err, "Template")
		return
	}

	// SECURITY-GATE: authorize read access to this template's files. A
	// denial reads as 404 (ptone/scion#1916), matching getTemplateV2.
	if !s.authorizeTemplateReadRoute(w, r, template, true) {
		return
	}
	if agentIdent := GetAgentIdentityFromContext(ctx); agentIdent != nil && s.agentStanding(ctx, agentIdent.ID()) != nil {
		NotFound(w, "Template")
		return
	}

	stor := s.GetStorage()
	if stor == nil {
		RuntimeError(w, "Storage not configured")
		return
	}

	if len(template.Files) == 0 {
		name := template.Slug
		if name == "" {
			name = template.Name
		}
		ValidationError(w, "template "+name+" ("+template.ID+") has no files — sync template files first with: scion template sync "+name, nil)
		return
	}

	// Every URL comes from this one row read: a blob row's URLs name
	// immutable blobs, so they keep returning this version even if a commit
	// lands while the client downloads.
	downloadURLs, manifestURL, expires, err := s.generateTemplateDownloadURLs(ctx, stor, template)
	if err != nil {
		slog.ErrorContext(ctx, "template download URLs failed", "template_id", id, "error", upstreamText(err.Error()))
		RuntimeError(w, fmt.Sprintf("template %q: failed to generate download URLs — run 'scion template validate %s' to diagnose", template.Name, template.Name))
		return
	}

	// For local storage, rewrite file:// URLs to HTTP proxy URLs
	if stor.Provider() == storage.ProviderLocal {
		hubURL := s.requestBaseURL(r)
		downloadURLs = rewriteLocalTemplateDownloadURLs(downloadURLs, hubURL, id, isBlobLayout(template))
		if GetBrokerIdentityFromContext(ctx) != nil && template.Scope == store.TemplateScopeUser {
			downloadURLs = appendAgentIDToDownloadURLs(downloadURLs, r.URL.Query().Get(api.AgentIDQueryParam))
		}
	}

	response := DownloadResponse{
		Files:       downloadURLs,
		ManifestURL: manifestURL,
		Expires:     expires,
		ContentHash: template.ContentHash,
	}

	writeJSON(w, http.StatusOK, response)
}

// handleTemplateValidate validates a template's storage consistency.
func (s *Server) handleTemplateValidate(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	ctx := r.Context()
	template, err := s.store.GetTemplate(ctx, id)
	if err != nil {
		writeStoreErr(w, err, "Template")
		return
	}

	// SECURITY-GATE: authorize read access to this template's validation
	// report. A denial reads as 404 (ptone/scion#1916), matching getTemplateV2.
	if !s.authorizeRead(w, r, templateResource(template), "Template") {
		return
	}

	rec := templateToRecord(template)
	rs := s.templateStore()
	report, err := rs.ValidateStorage(ctx, rec)
	if err != nil {
		// The error can carry the storage object path and the wrapped
		// backend error: log it rendered, answer fixed text
		// (ptone/scion#7498).
		slog.ErrorContext(ctx, "template validation failed", "template_id", template.ID, "error", upstreamText(err.Error()))
		RuntimeError(w, "validation failed")
		return
	}

	writeJSON(w, http.StatusOK, report)
}

// handleTemplateClone creates a copy of a template.
func (s *Server) handleTemplateClone(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()

	source, err := s.store.GetTemplate(ctx, id)
	if err != nil {
		// A genuinely missing source uses the same "Template not found"
		// message authorizeRead below writes on denial (ptone/scion#1916),
		// so the two outcomes cannot be told apart by message text either.
		writeStoreErr(w, err, "Template")
		return
	}

	// SECURITY-GATE: authorize read access to the source template before its
	// content is copied into the clone. The destination-scope check below
	// only authorizes ActionCreate at the destination; without this gate
	// that check alone would let any caller who may create a template
	// somewhere copy the contents of a source template they cannot
	// otherwise read. Reading the clone source is a read like any other
	// (ptone/scion#1916): use authorizeRead so a forbidden source template
	// reads as the same 404 as a nonexistent one, rather than a 403 that
	// confirms it exists.
	if !s.authorizeRead(w, r, templateResource(source), "Template") {
		return
	}

	var req CloneTemplateRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "Invalid request body: "+err.Error())
		return
	}

	if req.Name == "" {
		ValidationError(w, "name is required", nil)
		return
	}
	if refuseNonComponentResourceName(w, req.Name) {
		return
	}
	if !isValidTemplateScope(req.Scope) {
		ValidationError(w, fmt.Sprintf("invalid scope %q: must be \"global\", \"project\" or \"user\"", req.Scope), nil)
		return
	}

	// Resolve scope ID
	scopeID := req.ScopeID
	if scopeID == "" && req.ProjectID != "" {
		scopeID = req.ProjectID
	}

	// Authorize: check destination scope for ActionCreate. destScope is the
	// single value shared by this switch, the clone record below, and the
	// storage path resolution further down, so all three always agree on
	// which scope a clone targets (ptone/scion#1977). isValidTemplateScope
	// above already rejected anything other than "", "global", "project" or
	// "user" — including removed legacy scope names — so no further
	// normalization is needed here.
	destScope := req.Scope
	if destScope == "" {
		destScope = store.TemplateScopeProject
	}
	switch destScope {
	case store.TemplateScopeGlobal:
		userIdent := GetUserIdentityFromContext(ctx)
		if userIdent == nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "Authentication required", nil)
			return
		}
		decision := s.authzService.CheckAccessWithEvidence(ctx, userIdent,
			templateScopeResource(store.TemplateScopeGlobal, ""),
			catalogWriteAction(permissions.ResourceTemplate, store.TemplateScopeGlobal, ActionCreate),
			hubCollectionEvidence("template.create_global"))
		if !decision.Allowed {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "You do not have permission to create global resources", nil)
			return
		}
	case store.TemplateScopeProject:
		if agentIdent := GetAgentIdentityFromContext(ctx); agentIdent != nil {
			if !agentIdent.HasScope(ScopeAgentCreate) {
				writeError(w, http.StatusForbidden, ErrCodeForbidden, "Missing required scope", nil)
				return
			}
			if scopeID != agentIdent.ProjectID() {
				writeError(w, http.StatusForbidden, ErrCodeForbidden, "Agents can only manage resources within their own project", nil)
				return
			}
		} else if userIdent := GetUserIdentityFromContext(ctx); userIdent != nil {
			decision := s.authzService.CheckAccess(ctx, userIdent,
				templateScopeResource(store.TemplateScopeProject, scopeID), ActionCreate)
			if !decision.Allowed {
				writeError(w, http.StatusForbidden, ErrCodeForbidden, "You do not have permission to create resources in this project", nil)
				return
			}
		} else {
			writeError(w, http.StatusUnauthorized, "unauthorized", "Authentication required", nil)
			return
		}
	case store.TemplateScopeUser:
		userIdent := GetUserIdentityFromContext(ctx)
		if userIdent == nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "Authentication required", nil)
			return
		}
		if !requireProfileWriter(w, r) {
			return
		}
		// User scope: scopeID must match the authenticated user
		if scopeID == "" {
			scopeID = userIdent.ID()
		} else if scopeID != userIdent.ID() {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "You can only clone templates into your own user scope", nil)
			return
		}
		// The destination is a new record in the caller's user scope: a
		// user access token needs template:create on a hub boundary.
		if !s.authzService.CheckAccess(ctx, userIdent, templateUserScopeResource(userIdent), ActionCreate).Allowed {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "You do not have permission to create templates in your user scope", nil)
			return
		}
	default:
		writeError(w, http.StatusForbidden, ErrCodeForbidden, "Cloning into this resource scope is not supported", nil)
		return
	}

	// Refuse cloning over an app-managed template slug in the target project.
	if destScope == store.TemplateScopeProject && scopeID != "" {
		if existing, err := s.store.GetTemplateBySlug(ctx, api.Slugify(req.Name), destScope, scopeID); err == nil && existing != nil {
			if refuseAppManaged(w, existing.ManagedBy) {
				return
			}
		}
	}

	// Create new template based on source
	clone := &store.Template{
		ID:           api.NewUUID(),
		Name:         req.Name,
		Slug:         api.Slugify(req.Name),
		DisplayName:  source.DisplayName,
		Description:  source.Description,
		Scope:        destScope,
		ScopeID:      scopeID,
		ProjectID:    scopeID,
		BaseTemplate: source.ID, // Track the source template
		Status:       store.TemplateStatusPending,
	}

	// User-scoped clones set OwnerID and CreatedBy from the authenticated
	// user; global-scoped clones record CreatedBy only, leaving OwnerID
	// empty so the owner relationship confers no residual write authority.
	switch clone.Scope {
	case store.TemplateScopeUser:
		if userIdent := GetUserIdentityFromContext(ctx); userIdent != nil {
			clone.OwnerID = userIdent.ID()
			clone.CreatedBy = userIdent.ID()
		}
	case store.TemplateScopeGlobal:
		if userIdent := GetUserIdentityFromContext(ctx); userIdent != nil {
			clone.CreatedBy = userIdent.ID()
		}
	}

	// Detect a name collision at the destination BEFORE any storage write.
	// This is a fast path for the common, non-concurrent case: it lets an
	// ordinary colliding request fail with 409 before touching storage at
	// all. It is not sufficient on its own — two requests can both pass this
	// check before either has written a record — so the storage path below
	// is also made request-unique, and CreateTemplate's own uniqueness
	// constraint (handled further down) is what actually guarantees exactly
	// one request wins a given (scope, slug) destination.
	if existing, err := s.store.GetTemplateBySlug(ctx, clone.Slug, clone.Scope, clone.ScopeID); err != nil && !errors.Is(err, store.ErrNotFound) {
		writeErrorFromErr(w, err, "")
		return
	} else if existing != nil {
		writeError(w, http.StatusConflict, "conflict", "A resource with this slug already exists in the target scope. Choose a different name.", nil)
		return
	}
	if s.refuseGlobalTemplateName(ctx, w, clone.Scope, clone.Name, clone.Slug) {
		return
	}

	// Generate a storage path for the clone that is unique to this request
	// (suffixed with the clone's own ID) rather than deterministic from
	// (scope, scopeID, slug) alone. Two concurrent requests cloning into the
	// same destination name would otherwise compute the identical path; if
	// one of them then loses the race below and runs its failure-path
	// DeletePrefix, it would delete the files the other just copied. A
	// request-unique path means the failure cleanup below can only ever
	// remove a subtree this request itself created.
	//
	// The clone is always created in the blob layout (ptone/scion#4221):
	// its path is the row-unique <slug>.<id>, and the commit copies each
	// file the source references into the clone's own blobs.
	clone.Layout = store.TemplateLayoutBlobs
	storagePath := s.templateBlobStoragePath(clone)
	clone.StoragePath = storagePath

	stor := s.GetStorage()
	if stor != nil {
		clone.StorageBucket = stor.Bucket()
		clone.StorageURI = storage.StorageURIForPath(stor.Bucket(), storagePath)
	}

	// Create the clone through the commit path, which copies the files and
	// re-derives Harness, DefaultHarnessConfig and AgentConfig from them
	// instead of copying the source's derived fields (ptone/scion#4217).
	var createErr error
	if stor != nil && len(source.Files) > 0 && source.StoragePath != "" {
		clone.Status = store.TemplateStatusActive
		createErr = s.commitTemplateFiles(ctx, clone, source.Files, commitOpts{create: true, copyFrom: source})
	} else {
		clone.Harness = deriveTemplateIndex(nil, "", clone.Name).Harness
		createErr = s.store.CreateTemplate(ctx, clone)
	}

	if err := createErr; err != nil {
		if stor != nil {
			_ = stor.DeletePrefix(ctx, templateBlobPrefix(storagePath))
		}
		if errors.Is(err, store.ErrAlreadyExists) {
			writeError(w, http.StatusConflict, "conflict", "A resource with this slug already exists in the target scope. Choose a different name.", nil)
			return
		}
		writeTemplateCommitError(w, err)
		return
	}

	writeJSON(w, http.StatusCreated, clone)
}

// templateScopeResource builds an ad hoc "template" Resource for
// authorization checks that have a project or global scope to evaluate but
// no concrete store.Template record (e.g. authorizing a create or clone
// destination before the new record exists). scope should be
// store.TemplateScopeProject or store.TemplateScopeGlobal; scopeID is the
// owning project ID for project scope, and is ignored for global scope.
//
// User scope is deliberately not handled here — use
// templateUserScopeResource, which takes the authenticated UserIdentity
// directly instead of a bare scopeID string. See that function's doc for
// why the distinction matters (ptone/scion#2015).
//
// ptone/scion#1916: every ad hoc "template" Resource literal must set
// ScopeKind through this constructor (or templateResource, for a real
// record, or templateUserScopeResource, for user scope), never by hand —
// filterHubWideTemplateGrants only narrows the curated hub-member/hub-viewer
// grant when ScopeKind is populated, so a hand-built literal that forgets it
// would fall through unfiltered. See
// TestTemplateResourceLiterals_AllUseCanonicalConstructor.
func templateScopeResource(scope, scopeID string) Resource {
	r := Resource{Type: "template", ScopeKind: scope}
	if scope == store.TemplateScopeProject && scopeID != "" {
		r.ParentType = "project"
		r.ParentID = scopeID
	}
	return r
}

// templateUserScopeResource builds the ad hoc "template" Resource for the
// user-scope authorization check in template create (createTemplateV2), the
// user-scope counterpart to templateScopeResource.
//
// It takes the authenticated UserIdentity directly, never a bare scopeID
// string (ptone/scion#2015): Resource.OwnerID drives the kernel's
// "relationship grant: resource owner" check (authz.go), so whatever lands
// there gets ownership access to that scope. Taking UserIdentity makes
// sourcing OwnerID from an unvalidated request field a type error rather
// than a doc-comment violation.
//
// filterHubWideTemplateGrants (ptone/scion#1916) narrows the hub-member/
// hub-viewer system-scope grant to global-scope records only, so without
// OwnerID set here, a user-scope create would have no candidate binding.
func templateUserScopeResource(userIdent UserIdentity) Resource {
	return Resource{Type: "template", ScopeKind: store.TemplateScopeUser, OwnerID: userIdent.ID()}
}

// authorizeTemplateReadRoute is the shared read gate for every template read
// surface that must also admit a runtime broker: get, download, and files
// (template_file_handlers.go). A denial reads as 404, matching authorizeRead.
//
// An authenticated broker is scoped by brokerMayReadCatalogResource rather
// than admitted unconditionally: brokers read templates during agent
// creation (hydration) over HMAC auth and are not user principals, so the
// authorization kernel cannot evaluate them, but that is authority to
// hydrate the projects the broker serves plus the hub-wide catalog, not
// every project's or user's private template.
//
// A global-scope template is likewise allowed outright for an agent
// identity, ahead of the ordinary authorizeRead/CheckAccess call: the
// kernel's agent synthetic binding is project-scoped by design (see the
// comment on Decide's step 5b, authz.go) and deliberately does not carry a
// hub-wide-catalog exception, because that would leak into every other
// parentless resource type the kernel evaluates for agents. Applying the
// exception here instead — the same way catalogListReadBatch
// (authorized_list.go) applies it to list — keeps list and this per-ID read
// in agreement without widening what CheckAccess itself grants an agent.
// When allowAgentBound is true (per-ID get, download, and single-file read,
// but not directory listing), a broker whose signed request carries ?agentId=
// naming a live agent assigned to that broker with AppliedConfig.TemplateID
// matching this user-scoped template is also admitted
// (brokerMayReadUserTemplateForAgent, ptone/scion#5770).
func (s *Server) authorizeTemplateReadRoute(w http.ResponseWriter, r *http.Request, template *store.Template, allowAgentBound bool) bool {
	ctx := r.Context()
	if broker := GetBrokerIdentityFromContext(ctx); broker != nil {
		if s.brokerMayReadCatalogResource(ctx, broker, template.Scope, template.ScopeID) {
			return true
		}
		if allowAgentBound && s.brokerMayReadUserTemplateForAgent(ctx, broker, template, r.URL.Query().Get(api.AgentIDQueryParam)) {
			return true
		}
		NotFound(w, "Template")
		return false
	}
	if template.Scope == store.TemplateScopeGlobal {
		if agent := GetAgentIdentityFromContext(ctx); agent != nil {
			return true
		}
	}
	return s.authorizeRead(w, r, templateResource(template), "Template")
}

// computeContentHash computes the content hash a template or harness-config
// commit records for files. With the hub.content_hash_v2 experiment on it is
// transfer.ComputeContentHashV2, which covers paths, normalised modes and
// file hashes (ptone/scion#5658); while it is off (the default) it is
// transfer.ComputeContentHashV1, which covers file hashes only, so a
// rename-only or chmod-only re-upload is not visible to the expected-hash
// check, as before. The experiment is read at every call, so toggling it
// needs no restart. A nil server (no experiments) records v1.
//
// Rows keep the version they were last committed with until their next
// commit rewrites it (no backfill). The commit compare-and-swap stays a
// strict equality on the stored value, v1 or v2, so mixed rows are safe in
// both directions; accepting a v1 value that matches the v1 hash of the
// stored files would accept a stale commit over a rename-only or chmod-only
// change, the change v2 exists to detect. Skill versions do not use this
// hash: see computeSkillContentHash.
func (s *Server) computeContentHash(files []store.TemplateFile) string {
	return computeContentHashVersion(files, s != nil && s.experimentEnabled(experiments.ContentHashV2))
}

// computeContentHashVersion is the content hash of files: v2
// (transfer.ComputeContentHashV2) when v2 is set, otherwise v1
// (transfer.ComputeContentHashV1). It is a thin adapter over the canonical
// transfer implementations, also used by the transfer collector and the
// hubclient manifest builder, so the hub and its clients never compute
// divergent hashes for identical content.
func computeContentHashVersion(files []store.TemplateFile, v2 bool) string {
	if v2 {
		return transfer.ComputeContentHashV2(templateFileInfos(files))
	}
	return transfer.ComputeContentHashV1(templateFileInfos(files))
}

// computeSkillContentHash is the content hash of a skill version's files.
// It stays transfer.ComputeContentHashV1, which ignores paths and modes:
// published skill versions are immutable and pinned by this value (registry
// pins, content-addressed version lookup), and brokers verify an installed
// bundle by recomputing it. It is what skill_versions.content_hash records
// and what every contentHash field carries; see computeSkillContentHashV2
// for the hash that also covers paths and modes.
func computeSkillContentHash(files []store.TemplateFile) string {
	return transfer.ComputeContentHashV1(templateFileInfos(files))
}

// computeSkillContentHashV2 is skill content hash v2 (ptone/scion#5935):
// transfer.ComputeContentHashV2 over a skill version's files, so a rename,
// an executable-bit change and a content change each change it. It is
// derived, never stored: a published version's file list is immutable, so
// the value is stable, and versions published before v2 existed get one
// too. A file with no recorded mode counts as "0644", the mode the broker
// installs it with. The hub emits and accepts it only while the
// hub.skill_content_hash_v2 experiment is on.
func computeSkillContentHashV2(files []store.TemplateFile) string {
	return transfer.ComputeContentHashV2(templateFileInfos(files))
}

// resolvedSkillContentHashes recomputes the v1 and v2 skill content hashes
// of a resolved skill from its file list (path, per-file hash and mode),
// the metadata the broker verifies the downloaded files against. ok is
// false when there are no files or a file has no per-file hash, since the
// bundle hashes then cannot be recomputed.
func resolvedSkillContentHashes(files []DownloadURLInfo) (v1, v2 string, ok bool) {
	if len(files) == 0 {
		return "", "", false
	}
	infos := make([]transfer.FileInfo, len(files))
	for i, f := range files {
		if f.Hash == "" {
			return "", "", false
		}
		infos[i] = transfer.FileInfo{Path: f.Path, Size: f.Size, Hash: f.Hash, Mode: f.Mode}
	}
	return transfer.ComputeContentHashV1(infos), transfer.ComputeContentHashV2(infos), true
}

// templateFileInfos converts manifest entries to transfer.FileInfo.
func templateFileInfos(files []store.TemplateFile) []transfer.FileInfo {
	fileInfos := make([]transfer.FileInfo, len(files))
	for i, f := range files {
		fileInfos[i] = transfer.FileInfo{
			Path: f.Path,
			Size: f.Size,
			Hash: f.Hash,
			Mode: f.Mode,
		}
	}
	return fileInfos
}
