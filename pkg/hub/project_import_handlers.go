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
	"io"
	"net/http"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projecttransfer"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	errCodeImportConflicts         = "import_conflicts"
	errCodeAcknowledgementRequired = "executable_content_acknowledgement_required"

	// Extra allowance on top of MaxCompressedBytes for multipart headers and
	// the small JSON request part.
	importMultipartOverheadBytes = 2 << 20
)

// ProjectImportResponse is returned on 201 Created for a real import.
type ProjectImportResponse struct {
	Project   *store.Project                  `json:"project"`
	Digest    string                          `json:"digest"`
	Checklist []projecttransfer.ChecklistItem `json:"checklist,omitempty"`
	Warnings  []string                        `json:"warnings,omitempty"`
}

// ProjectImportChecklistResponse is returned by
// GET /api/v1/projects/{id}/import-checklist.
type ProjectImportChecklistResponse struct {
	Checklist []projecttransfer.ChecklistItem `json:"checklist"`
}

// handleProjectImportChecklist handles GET /api/v1/projects/{id}/import-checklist.
//
// Gated behind project.template_bundles. Requires project read permission.
// Statelessly re-derives the post-import checklist from AnnotationBundleRequirements
// and the project's current secrets, env vars, and Hub target state.
func (s *Server) handleProjectImportChecklist(w http.ResponseWriter, r *http.Request, projectID string) {
	if !s.experimentEnabled(experiments.ProjectTemplateBundles) {
		NotFound(w, "route")
		return
	}
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}
	if !checkAgentReadScope(w, r) {
		return
	}

	ctx := r.Context()
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Project")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return
	}
	if decision := s.authzService.CheckAccess(ctx, identity, projectResource(project), ActionRead); !decision.Allowed {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, "Insufficient permission to read project checklist", nil)
		return
	}

	checklist, err := s.computeProjectImportChecklist(ctx, project)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if checklist == nil {
		checklist = []projecttransfer.ChecklistItem{}
	}
	writeJSON(w, http.StatusOK, ProjectImportChecklistResponse{Checklist: checklist})
}

// handleProjectImport handles POST /api/v1/projects/import.
//
// Gated behind project.template_bundles via requireExperiment in Server.New.
// Requires a user identity with hub project.create and owner-grant coverage
// (agents receive 403).
func (s *Server) handleProjectImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.projectBundleImportTimeout())
	defer cancel()

	userIdent, err := s.authorizeProjectBundleImport(ctx, w)
	if err != nil {
		return
	}

	limits := s.projectBundleLimits()
	r.Body = http.MaxBytesReader(w, r.Body, limits.MaxCompressedBytes+importMultipartOverheadBytes)

	mr, err := r.MultipartReader()
	if err != nil {
		BadRequest(w, "Expected multipart/form-data request: "+err.Error())
		return
	}

	var (
		req    projecttransfer.ImportRequest
		bundle *projectbundle.Bundle
	)
	defer func() {
		if bundle != nil {
			_ = bundle.Close()
		}
	}()

	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeError(w, http.StatusRequestEntityTooLarge, projectbundle.ErrCodeBundleTooLarge,
					"Uploaded bundle exceeds maximum size limit", nil)
				return
			}
			BadRequest(w, "Failed to read multipart form: "+err.Error())
			return
		}

		switch part.FormName() {
		case "request":
			raw, readErr := io.ReadAll(io.LimitReader(part, 1<<20))
			_ = part.Close()
			if readErr != nil {
				BadRequest(w, "Failed to read request part: "+readErr.Error())
				return
			}
			if len(strings.TrimSpace(string(raw))) > 0 {
				dec := json.NewDecoder(bytes.NewReader(raw))
				dec.DisallowUnknownFields()
				if err := dec.Decode(&req); err != nil {
					BadRequest(w, "Invalid request JSON: "+err.Error())
					return
				}
				if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
					BadRequest(w, "Invalid request JSON: trailing data")
					return
				}
			}
		case "bundle":
			if bundle != nil {
				_ = part.Close()
				BadRequest(w, "Multiple bundle parts are not allowed")
				return
			}
			b, readErr := projectbundle.Read(part, limits)
			_ = part.Close()
			if readErr != nil {
				var maxErr *http.MaxBytesError
				if errors.As(readErr, &maxErr) {
					writeError(w, http.StatusRequestEntityTooLarge, projectbundle.ErrCodeBundleTooLarge,
						"Uploaded bundle exceeds maximum size limit", nil)
					return
				}
				if writeBundleError(w, readErr) {
					return
				}
				BadRequest(w, "Failed to read bundle: "+readErr.Error())
				return
			}
			bundle = b
		default:
			_, _ = io.Copy(io.Discard, part)
			_ = part.Close()
		}
	}

	if bundle == nil {
		ValidationError(w, "bundle part is required", map[string]interface{}{"field": "bundle"})
		return
	}

	facts := s.buildImportTargetFacts(ctx)

	plan, err := projecttransfer.Plan(bundle, req, facts)
	if err != nil {
		var selErr *projecttransfer.SelectionError
		if errors.As(err, &selErr) {
			writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError, selErr.Message, map[string]interface{}{"itemId": selErr.ItemID})
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	importedSettings := s.validateImportPlan(ctx, bundle, plan)

	if req.DryRun {
		writeJSON(w, http.StatusOK, plan)
		return
	}

	// Importing as a Hub project template requires hub-scope project.clone
	// (matching clone's AsTemplate authorization, design-1174.md §4.6, AC-F8).
	if req.AsTemplate {
		if !s.authzService.Decide(ctx, AuthzRequest{
			Principal:  principalContextForIdentity(userIdent),
			Credential: credentialContextForIdentity(userIdent),
			Resource:   Resource{Type: "project", ID: "hub"},
			Action:     Action("clone"),
			Permission: "project.clone",
		}).Allowed {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				"Insufficient permission to import project as a Hub template", nil)
			return
		}
	}

	// Importing a pre-start hook requires the exact same authorization gate as
	// direct hook creation (interactive session credential + hub-scope
	// project.manage_pre_start_hooks; no scoped access tokens, C1).
	if plan.PreStartHook != nil {
		if !s.authorizePreStartHookWrite(w, ctx, Resource{Type: "project", ID: "hub"}) {
			return
		}
	}

	if strings.TrimSpace(req.ExpectedDigest) == "" {
		writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError,
			"expectedDigest is required for non-dryRun import",
			map[string]interface{}{"field": "expectedDigest"})
		return
	}
	if req.ExpectedDigest != bundle.Digest {
		writeError(w, http.StatusConflict, projectbundle.ErrCodeIntegrityMismatch,
			"Bundle digest does not match expectedDigest",
			map[string]interface{}{
				"expectedDigest": req.ExpectedDigest,
				"actualDigest":   bundle.Digest,
			})
		return
	}

	if len(plan.Conflicts) > 0 {
		writeError(w, http.StatusConflict, errCodeImportConflicts,
			"Bundle contains unresolved naming conflicts",
			map[string]interface{}{"conflicts": plan.Conflicts})
		return
	}

	if len(plan.Violations) > 0 {
		writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError,
			"Bundle failed validation checks",
			map[string]interface{}{"violations": plan.Violations})
		return
	}

	// Require explicit human acknowledgement when the plan contains executable
	// content (e.g. an active pre-start hook, design-1174.md §4.7 S8/S9, AC-S5).
	if len(plan.Acknowledgements) > 0 && !req.AcknowledgeExecutableContent {
		writeError(w, http.StatusUnprocessableEntity, errCodeAcknowledgementRequired,
			"Bundle contains executable content that must be acknowledged before import (set acknowledgeExecutableContent: true)",
			map[string]interface{}{"acknowledgements": plan.Acknowledgements})
		return
	}

	s.executeProjectImport(ctx, w, userIdent.ID(), bundle, plan, req, importedSettings)
}

func (s *Server) authorizeProjectBundleImport(ctx context.Context, w http.ResponseWriter) (UserIdentity, error) {
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return nil, errors.New("unauthenticated")
	}

	userIdent, ok := identity.(UserIdentity)
	if !ok {
		Forbidden(w)
		return nil, errors.New("non-user identity")
	}

	if reason := projectBundleTokenDenial(userIdent, "project.import"); reason != "" {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Insufficient permission to import projects", nil)
		return nil, errors.New("forbidden: " + reason)
	}

	if !s.projectCreateDecision(ctx, userIdent).Allowed {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Insufficient permission to import projects", nil)
		return nil, errors.New("forbidden: cannot create projects")
	}

	return userIdent, nil
}

func writeBundleError(w http.ResponseWriter, err error) bool {
	var be *projectbundle.Error
	if !errors.As(err, &be) {
		return false
	}
	details := make(map[string]interface{})
	if be.Path != "" {
		details["path"] = be.Path
	}
	for k, v := range be.Details {
		details[k] = v
	}
	if len(details) == 0 {
		details = nil
	}

	switch be.Code {
	case projectbundle.ErrCodeBundleTooLarge:
		writeError(w, http.StatusRequestEntityTooLarge, be.Code, be.Message, details)
	case projectbundle.ErrCodeInvalidBundle, projectbundle.ErrCodeUnsupportedVersion, projectbundle.ErrCodeIntegrityMismatch:
		writeError(w, http.StatusUnprocessableEntity, be.Code, be.Message, details)
	default:
		writeError(w, http.StatusBadRequest, be.Code, be.Message, details)
	}
	return true
}
