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
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projecttransfer"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
)

// ExportProjectRequest is the optional JSON body for
// POST /api/v1/projects/{id}/export.
type ExportProjectRequest struct {
	Metadata     *projecttransfer.ExportMetadataOverride `json:"metadata,omitempty"`
	Selection    *projecttransfer.Selection              `json:"selection,omitempty"`
	ManifestOnly bool                                    `json:"manifestOnly,omitempty"`
	AppMode      string                                  `json:"appMode,omitempty"`
}

// ExportInventoryRequest is the optional JSON body for
// GET /api/v1/projects/{id}/export-inventory when passing selection in a body.
type ExportInventoryRequest struct {
	Selection *projecttransfer.Selection `json:"selection,omitempty"`
	AppMode   string                     `json:"appMode,omitempty"`
}

// resolveExportAppMode validates rawAppMode and loads the project's app binding
// when project.applications is enabled. When inventoryFallback is true and
// rawAppMode is empty on a non-SCM (upload/local) binding, it falls back to
// inline so export-inventory inspection succeeds.
func resolveExportAppMode(ctx context.Context, s *Server, w http.ResponseWriter, projectID, rawAppMode string, inventoryFallback bool) (*store.ProjectAppBinding, string, bool) {
	mode := strings.TrimSpace(rawAppMode)
	if mode != "" && mode != projecttransfer.AppModeReference && mode != projecttransfer.AppModeInline {
		ValidationError(w, "appMode must be \"reference\" or \"inline\"", map[string]interface{}{"field": "appMode"})
		return nil, "", false
	}

	if !s.applicationsEnabled() {
		if mode == projecttransfer.AppModeReference {
			ValidationError(w, "appMode=reference requires the project.applications experiment", map[string]interface{}{"field": "appMode"})
			return nil, "", false
		}
		return nil, projecttransfer.AppModeInline, true
	}

	binding, err := s.appBindingService().GetBinding(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			if mode == projecttransfer.AppModeReference {
				ValidationError(w, "Project is not bound to a Scion Application; appMode=reference requires a bound application", map[string]interface{}{"field": "appMode"})
				return nil, "", false
			}
			return nil, projecttransfer.AppModeInline, true
		}
		writeErrorFromErr(w, err, "")
		return nil, "", false
	}

	// Default to reference when bound (design-app.md §4.9).
	explicitMode := mode != ""
	if mode == "" {
		mode = projecttransfer.AppModeReference
	}
	if mode == projecttransfer.AppModeInline {
		return binding, projecttransfer.AppModeInline, true
	}

	// Reference mode requires an SCM binding in healthy apply_state.
	if binding.SourceKind == store.AppSourceKindUpload || binding.SourceKind == store.AppSourceKindLocal || strings.TrimSpace(binding.SourceURL) == "" {
		if inventoryFallback && !explicitMode {
			return binding, projecttransfer.AppModeInline, true
		}
		writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError,
			"Reference export is not supported for "+binding.SourceKind+" application bindings; use appMode=\"inline\"",
			map[string]interface{}{"field": "appMode", "sourceKind": binding.SourceKind})
		return nil, "", false
	}
	if binding.ApplyState != store.AppApplyStateOK {
		if inventoryFallback && !explicitMode {
			return binding, projecttransfer.AppModeInline, true
		}
		writeError(w, http.StatusConflict, ErrCodeAppApplyIncomplete,
			"Application binding apply_state is not ok; retry upgrade or rollback before reference export",
			map[string]interface{}{"applyState": binding.ApplyState})
		return nil, "", false
	}
	return binding, projecttransfer.AppModeReference, true
}

// handleProjectExportInventory handles GET /api/v1/projects/{id}/export-inventory.
//
// Gated behind project.template_bundles. Requires a user identity with
// project.update on the source project plus the project.export token ceiling
// (agents receive 403).
func (s *Server) handleProjectExportInventory(w http.ResponseWriter, r *http.Request, projectID string) {
	if !s.experimentEnabled(experiments.ProjectTemplateBundles) {
		NotFound(w, "route")
		return
	}
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	ctx := r.Context()

	src, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Project")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	if err := s.authorizeProjectExport(ctx, w, src); err != nil {
		return
	}

	sel := selectionFromQuery(r)
	rawAppMode := strings.TrimSpace(r.URL.Query().Get("appMode"))
	if r.Body != nil {
		var bodyReq ExportInventoryRequest
		if err := readJSON(r, &bodyReq); err != nil && !errors.Is(err, io.EOF) {
			BadRequest(w, "Invalid request body: "+err.Error())
			return
		}
		if bodyReq.Selection != nil && !bodyReq.Selection.IsEmpty() {
			if sel == nil {
				sel = bodyReq.Selection
			} else {
				sel.Include = append(sel.Include, bodyReq.Selection.Include...)
				sel.Exclude = append(sel.Exclude, bodyReq.Selection.Exclude...)
			}
		}
		if rawAppMode == "" && strings.TrimSpace(bodyReq.AppMode) != "" {
			rawAppMode = strings.TrimSpace(bodyReq.AppMode)
		}
	}

	binding, appMode, ok := resolveExportAppMode(ctx, s, w, src.ID, rawAppMode, true)
	if !ok {
		return
	}

	collector := &projecttransfer.Collector{
		ScionVersion: version.Version,
		FilterLabels: func(labels map[string]string) map[string]string {
			return filterPortableProjectLabels(labels, true)
		},
		AppBinding: binding,
		AppMode:    appMode,
	}
	inv, err := collector.Inventory(ctx, &hubExportSource{s: s}, src.ID, sel)
	if err != nil {
		var selErr *projecttransfer.SelectionError
		if errors.As(err, &selErr) {
			writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError, selErr.Message, map[string]interface{}{"itemId": selErr.ItemID})
			return
		}
		if writeBundleError(w, err) {
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	writeJSON(w, http.StatusOK, inv)
}

func selectionFromQuery(r *http.Request) *projecttransfer.Selection {
	q := r.URL.Query()
	includes := trimNonEmptyValues(q["include"])
	excludes := trimNonEmptyValues(q["exclude"])
	if len(includes) == 0 && len(excludes) == 0 {
		return nil
	}
	return &projecttransfer.Selection{
		Include: includes,
		Exclude: excludes,
	}
}

func trimNonEmptyValues(vals []string) []string {
	var out []string
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// handleProjectExport handles POST /api/v1/projects/{id}/export.
//
// Gated behind project.template_bundles. Requires a user identity with
// project.update on the source project (agents receive 403).
func (s *Server) handleProjectExport(w http.ResponseWriter, r *http.Request, projectID string) {
	if !s.experimentEnabled(experiments.ProjectTemplateBundles) {
		NotFound(w, "route")
		return
	}
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()

	src, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Project")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	if err := s.authorizeProjectExport(ctx, w, src); err != nil {
		return
	}

	var req ExportProjectRequest
	if r.Body != nil {
		if err := readJSON(r, &req); err != nil && !errors.Is(err, io.EOF) {
			BadRequest(w, "Invalid request body: "+err.Error())
			return
		}
	}

	binding, appMode, ok := resolveExportAppMode(ctx, s, w, src.ID, req.AppMode, false)
	if !ok {
		return
	}

	collector := &projecttransfer.Collector{
		ScionVersion: version.Version,
		FilterLabels: func(labels map[string]string) map[string]string {
			return filterPortableProjectLabels(labels, true)
		},
		AppBinding: binding,
		AppMode:    appMode,
	}
	collected, err := collector.CollectWithSelection(ctx, &hubExportSource{s: s}, src.ID, req.Metadata, req.Selection)
	if err != nil {
		var selErr *projecttransfer.SelectionError
		if errors.As(err, &selErr) {
			writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError, selErr.Message, map[string]interface{}{"itemId": selErr.ItemID})
			return
		}
		if writeBundleError(w, err) {
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	limits := s.projectBundleLimits()
	var (
		digest      string
		yamlBytes   []byte
		archiveBuf  bytes.Buffer
		contentType string
	)
	if req.ManifestOnly {
		yamlBytes, digest, err = projectbundle.RenderManifestYAML(collected.Manifest, collected.Files, limits)
		if err != nil {
			if writeBundleError(w, err) {
				return
			}
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to render project bundle manifest: "+err.Error(), nil)
			return
		}
		contentType = "application/yaml"
	} else {
		digest, err = projectbundle.Write(&archiveBuf, collected.Manifest, collected.Files, limits)
		if err != nil {
			if writeBundleError(w, err) {
				return
			}
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to write project bundle: "+err.Error(), nil)
			return
		}
		contentType = "application/gzip"
	}

	actorID := ""
	if ident := GetIdentityFromContext(ctx); ident != nil {
		actorID = ident.ID()
	}
	itemCount := len(collected.Manifest.Templates) + len(collected.Manifest.HarnessConfigs) +
		len(collected.Manifest.Skills) + len(collected.Manifest.SkillInjections) +
		len(collected.Manifest.EnvVars) + len(collected.Manifest.RequiredSecrets) +
		len(collected.Manifest.Settings)
	if collected.Manifest.PreStartHook != nil {
		itemCount++
	}
	slog.InfoContext(ctx, "audit: project.export",
		"event", "project.export",
		"project_id", src.ID,
		"actor_id", actorID,
		"bundle_digest", digest,
		"item_count", itemCount,
		"manifest_only", req.ManifestOnly,
	)

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Scion-Bundle-Digest", digest)
	if req.ManifestOnly {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(yamlBytes)
		return
	}

	filename := bundleExportFilename(collected.Manifest.Metadata.Name, collected.Manifest.Metadata.Version)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(archiveBuf.Bytes())
}

func (s *Server) authorizeProjectExport(ctx context.Context, w http.ResponseWriter, src *store.Project) error {
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return errors.New("unauthenticated")
	}

	userIdent, ok := identity.(UserIdentity)
	if !ok {
		Forbidden(w)
		return errors.New("non-user identity")
	}

	decision := s.authzService.CheckAccess(ctx, userIdent, Resource{
		Type:    "project",
		ID:      src.ID,
		OwnerID: src.OwnerID,
	}, ActionUpdate)
	if !decision.Allowed {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Insufficient permission to export project: exporting needs project owner or admin access", nil)
		return errors.New("forbidden: cannot update source")
	}

	if reason := projectBundleTokenDenial(userIdent, "project.export"); reason != "" {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Insufficient permission to export project", nil)
		return errors.New("forbidden: " + reason)
	}
	return nil
}

// projectBundleTokenDenial returns a denial reason when a scoped user access
// token does not carry permissionID in its ceiling or when permissionID is not
// eligible for the token's boundary kind. Non-scoped identities return "".
func projectBundleTokenDenial(identity Identity, permissionID string) string {
	scoped, ok := identity.(*ScopedUserIdentity)
	if !ok {
		return ""
	}
	if scoped == nil || !scoped.Ceiling().Allows(permissionID) {
		return "token ceiling does not allow " + permissionID
	}
	boundary := scoped.Boundary()
	if !boundary.Valid() || !permissionEligibleForBoundary(permissionID, boundary.Kind) {
		return permissionID + " is not eligible for this token boundary"
	}
	return ""
}

func bundleExportFilename(name, ver string) string {
	base := name
	if base == "" {
		base = "project"
	}
	if ver != "" {
		safeVer := strings.Map(func(r rune) rune {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
				return r
			default:
				return '-'
			}
		}, ver)
		safeVer = strings.Trim(safeVer, ".-_")
		if safeVer != "" {
			base += "-" + safeVer
		}
	}
	return base + projectbundle.DefaultExtension
}
