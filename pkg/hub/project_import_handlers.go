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
	"mime"
	"net/http"
	"os"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/appsnapshot"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/appbinding"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projecttransfer"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/util/urlredact"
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
	Project        *store.Project                  `json:"project"`
	Digest         string                          `json:"digest"`
	SnapshotDigest string                          `json:"snapshotDigest,omitempty"`
	SourceCommit   string                          `json:"sourceCommit,omitempty"`
	AppBinding     *store.ProjectAppBinding        `json:"appBinding,omitempty"`
	Checklist      []projecttransfer.ChecklistItem `json:"checklist,omitempty"`
	Warnings       []string                        `json:"warnings,omitempty"`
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

	mediaType, _, parseCTErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if parseCTErr != nil {
		BadRequest(w, "Expected multipart/form-data or application/json request")
		return
	}

	var (
		req               projecttransfer.ImportRequest
		bundle            *projectbundle.Bundle
		refBundle         *projectbundle.Bundle
		refFetched        string
		sourceIdx         projectbundle.Index
		hasSourceIdx      bool
		resolvedTemplates []appsnapshot.ResolvedTemplate
		stageCleanup      func()
		refStageCleanup   func()
		fetchedDir        string
		sourceCommit      string
		sanitizedURL      string
		sourceRef         string
		appSrcKind        = store.AppSourceKindSCM
		bundleSource      = "upload"
	)
	defer func() {
		if stageCleanup != nil {
			stageCleanup()
		}
		if refStageCleanup != nil {
			refStageCleanup()
		}
		if bundle != nil {
			_ = bundle.Close()
		}
		if refBundle != nil {
			_ = refBundle.Close()
		}
		if fetchedDir != "" {
			_ = os.RemoveAll(fetchedDir)
		}
		if refFetched != "" {
			_ = os.RemoveAll(refFetched)
		}
	}()

	switch mediaType {
	case "application/json":
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		raw, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			var maxErr *http.MaxBytesError
			if errors.As(readErr, &maxErr) {
				writeError(w, http.StatusRequestEntityTooLarge, ErrCodeInvalidRequest,
					"JSON import request body exceeds maximum size limit", nil)
				return
			}
			BadRequest(w, "Failed to read request body: "+readErr.Error())
			return
		}
		if len(strings.TrimSpace(string(raw))) == 0 {
			ValidationError(w, "sourceUrl is required for JSON import requests", map[string]interface{}{"field": "sourceUrl"})
			return
		}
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

		sourceURL := strings.TrimSpace(req.SourceURL)
		if sourceURL == "" {
			ValidationError(w, "sourceUrl is required for JSON import requests", map[string]interface{}{"field": "sourceUrl"})
			return
		}
		if hasBundleControlChars(sourceURL) {
			ValidationError(w, "sourceUrl must not contain control characters", map[string]interface{}{"field": "sourceUrl"})
			return
		}

		isAppBind := req.Application != nil && req.Application.Bind
		if isAppBind && !s.applicationsEnabled() {
			NotFound(w, "route")
			return
		}

		requestedAppSourceKind := ""
		if req.Application != nil {
			requestedAppSourceKind = strings.TrimSpace(req.Application.SourceKind)
			if requestedAppSourceKind != "" &&
				requestedAppSourceKind != store.AppSourceKindSCM &&
				requestedAppSourceKind != store.AppSourceKindLocal {
				ValidationError(w, "application.sourceKind must be \"scm\" or \"local\"",
					map[string]interface{}{"field": "application.sourceKind"})
				return
			}
		}

		isLocalAppBind := isAppBind &&
			(requestedAppSourceKind == store.AppSourceKindLocal ||
				(requestedAppSourceKind == "" && appbinding.IsLocalSourceRef(sourceURL)))

		if isLocalAppBind {
			// Security control A6 / AC-7: source_kind=local is workstation-only.
			if !s.workstation {
				writeError(w, http.StatusForbidden, ErrCodeAppLocalSourceRefused,
					"Local application sources (source_kind=local) are only supported on workstation Hubs", nil)
				return
			}
			localDir, localErr := appbinding.ResolveLocalSourceDir(sourceURL)
			if localErr != nil {
				ValidationError(w, localErr.Error(), map[string]interface{}{"field": "sourceUrl"})
				return
			}
			b, idx, readErr := projectbundle.ReadSourceDir(localDir, projectbundle.DefaultSourceLimits())
			if readErr != nil {
				if writeBundleError(w, readErr) {
					return
				}
				BadRequest(w, "Failed to read application source from local directory")
				return
			}
			if b.Manifest.Application == nil {
				_ = b.Close()
				writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError,
					"Local source directory does not declare a v1alpha2 application section", nil)
				return
			}
			staged, stageErr := resolveURITemplatesForApp(s, ctx, localDir, b, idx, preProjectURITemplateCredFor(s, userIdent))
			if stageErr != nil {
				_ = b.Close()
				writeURITemplateStageError(s, w, stageErr)
				return
			}
			if staged.Bundle != b {
				_ = b.Close()
				cleanup := staged.Cleanup
				stageCleanup = func() {
					cleanup()
					bundle = nil
				}
			}
			bundle = staged.Bundle
			sourceIdx = staged.Index
			resolvedTemplates = staged.ResolvedTemplates
			hasSourceIdx = true
			appSrcKind = store.AppSourceKindLocal
			sanitizedURL = localDir
			bundleSource = "local:" + escapeBundleControlChars(localDir)
		} else {
			// Enforce remote import source policy via #1421 seam (S5, AC-S7).
			if s.workstation {
				if !config.IsRemoteURI(sourceURL) {
					BadRequest(w, "sourceUrl must be a remote URI (http://, https://, or rclone)")
					return
				}
			} else if s.refuseImportSource(w, sourceURL) {
				return
			}

			fetched, fetchErr := s.fetchRemoteForImportWithResult(ctx, scmScopeUserThenHub, userIdent.ID(), sourceURL)
			if fetchErr != nil {
				s.writeRemoteProjectImportFetchError(w, fetchErr)
				return
			}
			fetchedDir = fetched.Path
			sourceCommit = fetched.Commit
			sanitizedURL = util.StripGitURLCredentials(sourceURL)
			sourceRef = fetched.Ref
			if sourceRef == "" {
				sourceRef = appbinding.ExtractSourceRef(sanitizedURL)
			}
			bundleSource = sanitizeBundleSourceProvenance(sourceURL, sourceCommit)

			if isAppBind {
				if sourceCommit == "" {
					writeError(w, http.StatusUnprocessableEntity, ErrCodeAppSourceUnpinnable,
						"application.bind requires an SCM source that resolves to a pinned commit SHA", nil)
					return
				}
				b, idx, readErr := projectbundle.ReadSourceDir(fetchedDir, projectbundle.DefaultSourceLimits())
				if readErr != nil {
					if writeBundleError(w, readErr) {
						return
					}
					BadRequest(w, "Failed to read application source from remote repository")
					return
				}
				staged, stageErr := resolveURITemplatesForApp(s, ctx, fetchedDir, b, idx, preProjectURITemplateCredFor(s, userIdent))
				if stageErr != nil {
					_ = b.Close()
					writeURITemplateStageError(s, w, stageErr)
					return
				}
				if staged.Bundle != b {
					_ = b.Close()
					cleanup := staged.Cleanup
					stageCleanup = func() {
						cleanup()
						bundle = nil
					}
				}
				bundle = staged.Bundle
				sourceIdx = staged.Index
				resolvedTemplates = staged.ResolvedTemplates
				hasSourceIdx = true
			} else {
				b, readErr := projectbundle.ReadDir(fetchedDir, limits)
				if readErr != nil {
					if writeBundleError(w, readErr) {
						return
					}
					BadRequest(w, "Failed to read bundle from remote source")
					return
				}
				bundle = b
			}
		}

	case "multipart/form-data":
		r.Body = http.MaxBytesReader(w, r.Body, limits.MaxCompressedBytes+importMultipartOverheadBytes)

		mr, err := r.MultipartReader()
		if err != nil {
			BadRequest(w, "Expected multipart/form-data request: "+err.Error())
			return
		}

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

		if strings.TrimSpace(req.SourceURL) != "" {
			ValidationError(w, "sourceUrl cannot be combined with a multipart bundle upload", map[string]interface{}{"field": "sourceUrl"})
			return
		}
		if bundle == nil {
			ValidationError(w, "bundle part is required", map[string]interface{}{"field": "bundle"})
			return
		}
		if req.Application != nil && req.Application.Bind {
			if !s.applicationsEnabled() {
				NotFound(w, "route")
				return
			}
			writeError(w, http.StatusUnprocessableEntity, ErrCodeAppSourceUnpinnable,
				"application.bind currently requires an SCM sourceUrl with a pinned commit SHA", nil)
			return
		}

	default:
		BadRequest(w, "Expected multipart/form-data or application/json request")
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
	plan.SourceCommit = sourceCommit
	importedSettings := s.validateImportPlan(ctx, bundle, plan)

	var appInstall *appInstallOptions
	if req.Application != nil && req.Application.Bind && bundle.Manifest.Application != nil && hasSourceIdx {
		mountName := bundle.Manifest.Application.EffectiveMountName(bundle.Manifest.Metadata.Name)
		// Effective shared dirs follow applyNewProjectDefaults: the Hub default
		// applies only when the manifest declares none.
		var effectiveSharedDirs []api.SharedDir
		if plan.Project != nil {
			effectiveSharedDirs = plan.Project.SharedDirs
		}
		if len(effectiveSharedDirs) == 0 {
			effectiveSharedDirs = s.defaultProjectSharedDirs()
		}
		if appbinding.HasMountNameCollision(mountName, effectiveSharedDirs) {
			writeError(w, http.StatusConflict, ErrCodeAppMountNameConflict,
				"Application mountName \""+mountName+"\" collides with a project shared directory of the same name",
				map[string]interface{}{"mountName": mountName})
			return
		}
		// Planning only: blobs and the app_snapshots row are written by the
		// executor after every validation and authorization check has passed.
		snapRes, snapErr := s.appBindingService().PlanSnapshotWithResolvedTemplates(bundle, sourceIdx, resolvedTemplates)
		if snapErr != nil {
			slog.Error("project import: failed to plan application snapshot", "error", snapErr)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to build application snapshot", nil)
			return
		}
		plan.SnapshotDigest = snapRes.Digest
		plan.ResolvedTemplates = resolvedTemplates
		if plan.Application != nil {
			plan.Application.BinaryPaths = snapRes.BinaryPaths
			plan.Application.HasBinaries = snapRes.HasBinaries
			plan.Application.FileCount = snapRes.FileCount
			plan.Application.TotalBytes = snapRes.TotalBytes
		}
		appInstall = &appInstallOptions{
			ManagedBy:         store.ManagedByApp,
			SourceKind:        appSrcKind,
			Snapshot:          snapRes,
			SourceURL:         sanitizedURL,
			SourceRef:         sourceRef,
			SourceCommit:      sourceCommit,
			MountName:         mountName,
			PathOnPATH:        bundle.Manifest.Application.PathEnabled(),
			ResolvedTemplates: resolvedTemplates,
		}
	} else if bundle.Manifest.Application != nil && bundle.Manifest.Application.Source != nil {
		// Reference-exported bundle (design-app.md §4.9): fetch the referenced
		// SCM application at its pinned commit, verify its snapshot digest,
		// plan the app install, and combine it with the user-owned overlay.
		if !s.applicationsEnabled() {
			NotFound(w, "route")
			return
		}
		appSrc := bundle.Manifest.Application.Source
		refURL := strings.TrimSpace(appSrc.URL)
		if s.workstation {
			if !config.IsRemoteURI(refURL) {
				BadRequest(w, "application.source.url must be a remote URI")
				return
			}
		} else if s.refuseImportSource(w, refURL) {
			return
		}
		fetchURL, urlErr := withSourceURLRef(refURL, appSrc.Ref, appSrc.Commit)
		if urlErr != nil {
			ValidationError(w, urlErr.Error(), map[string]interface{}{"field": "application.source.url"})
			return
		}
		fetched, fetchErr := s.fetchSCMForAppUpgrade(ctx, scmScopeUserThenHub, userIdent.ID(), refURL, appSrc.Ref, appSrc.Commit, fetchURL)
		if fetchErr != nil {
			s.writeRemoteProjectImportFetchError(w, fetchErr)
			return
		}
		refFetched = fetched.Path
		if fetched.Commit == "" || fetched.Commit != appSrc.Commit {
			writeError(w, http.StatusConflict, projectbundle.ErrCodeIntegrityMismatch,
				"Referenced application source commit does not match manifest application.source.commit",
				map[string]interface{}{
					"expectedSourceCommit": escapeBundleControlChars(appSrc.Commit),
					"actualSourceCommit":   escapeBundleControlChars(fetched.Commit),
				})
			return
		}
		rb, rIdx, readErr := projectbundle.ReadSourceDir(refFetched, projectbundle.DefaultSourceLimits())
		if readErr != nil {
			if writeBundleError(w, readErr) {
				return
			}
			BadRequest(w, "Failed to read referenced application source from remote repository")
			return
		}
		refStaged, refStageErr := resolveURITemplatesForApp(s, ctx, refFetched, rb, rIdx, preProjectURITemplateCredFor(s, userIdent))
		if refStageErr != nil {
			_ = rb.Close()
			writeURITemplateStageError(s, w, refStageErr)
			return
		}
		if refStaged.Bundle != rb {
			_ = rb.Close()
			cleanup := refStaged.Cleanup
			refStageCleanup = func() {
				cleanup()
				refBundle = nil
			}
		}
		refBundle = refStaged.Bundle
		rIdx = refStaged.Index
		refResolvedTemplates := refStaged.ResolvedTemplates
		if refBundle.Manifest.Application == nil {
			writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError,
				"Referenced application source does not declare a v1alpha2 application section", nil)
			return
		}
		snapRes, snapErr := s.appBindingService().PlanSnapshotWithResolvedTemplates(refBundle, rIdx, refResolvedTemplates)
		if snapErr != nil {
			slog.Error("project import: failed to plan referenced application snapshot", "error", snapErr)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to build referenced application snapshot", nil)
			return
		}
		if snapRes.Digest != appSrc.Digest {
			writeError(w, http.StatusConflict, projectbundle.ErrCodeIntegrityMismatch,
				"Referenced application snapshot digest does not match manifest application.source.digest",
				map[string]interface{}{
					"expectedDigest": escapeBundleControlChars(appSrc.Digest),
					"actualDigest":   snapRes.Digest,
				})
			return
		}
		refReq := projecttransfer.ImportRequest{
			Name:        req.Name,
			Slug:        req.Slug,
			DryRun:      req.DryRun,
			Resolutions: req.Resolutions,
		}
		refPlan, refPlanErr := projecttransfer.Plan(refBundle, refReq, facts)
		if refPlanErr != nil {
			writeErrorFromErr(w, refPlanErr, "")
			return
		}
		refSettings := s.validateImportPlan(ctx, refBundle, refPlan)

		mountName := bundle.Manifest.Application.EffectiveMountName(refBundle.Manifest.Metadata.Name)
		if refBundle.Manifest.Application.MountName != "" && bundle.Manifest.Application.MountName == "" {
			mountName = refBundle.Manifest.Application.MountName
		}
		var effectiveSharedDirs []api.SharedDir
		if plan.Project != nil {
			effectiveSharedDirs = append(effectiveSharedDirs, plan.Project.SharedDirs...)
		}
		if refPlan.Project != nil {
			effectiveSharedDirs = append(effectiveSharedDirs, refPlan.Project.SharedDirs...)
		}
		if len(effectiveSharedDirs) == 0 {
			effectiveSharedDirs = s.defaultProjectSharedDirs()
		}
		if appbinding.HasMountNameCollision(mountName, effectiveSharedDirs) {
			writeError(w, http.StatusConflict, ErrCodeAppMountNameConflict,
				"Application mountName \""+mountName+"\" collides with a project shared directory of the same name",
				map[string]interface{}{"mountName": mountName})
			return
		}

		// Merge referenced app plan into outer plan for dry-run preview & validation.
		sourceCommit = fetched.Commit
		plan.SourceCommit = sourceCommit
		plan.SnapshotDigest = snapRes.Digest
		if refPlan.Application != nil {
			appSummary := *refPlan.Application
			appSummary.MountName = mountName
			appSummary.BinaryPaths = snapRes.BinaryPaths
			appSummary.HasBinaries = snapRes.HasBinaries
			appSummary.FileCount = snapRes.FileCount
			appSummary.TotalBytes = snapRes.TotalBytes
			plan.Application = &appSummary
		}
		plan.Conflicts = append(plan.Conflicts, refPlan.Conflicts...)
		plan.Violations = append(plan.Violations, refPlan.Violations...)
		plan.Acknowledgements = append(plan.Acknowledgements, refPlan.Acknowledgements...)
		plan.Checklist = append(plan.Checklist, refPlan.Checklist...)
		plan.Warnings = append(plan.Warnings, refPlan.Warnings...)
		if refSettings != nil {
			// Overlay user bundle settings on top of app defaults.
			merged := *refSettings
			if importedSettings != nil {
				mergeProjectSettingsOverlay(&merged, importedSettings)
			}
			importedSettings = &merged
		}

		appInstall = &appInstallOptions{
			ManagedBy:                  store.ManagedByApp,
			SourceKind:                 store.AppSourceKindSCM,
			Snapshot:                   snapRes,
			SourceURL:                  util.StripGitURLCredentials(refURL),
			SourceRef:                  appSrc.Ref,
			SourceCommit:               fetched.Commit,
			MountName:                  mountName,
			PathOnPATH:                 refBundle.Manifest.Application.PathEnabled(),
			ReferenceBundle:            refBundle,
			ReferencePlan:              refPlan,
			ReferenceResolvedTemplates: refResolvedTemplates,
		}
		plan.ResolvedTemplates = refResolvedTemplates
	}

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
	hasPreStartHook := plan.PreStartHook != nil ||
		(appInstall != nil && appInstall.ReferencePlan != nil && appInstall.ReferencePlan.PreStartHook != nil)
	if hasPreStartHook {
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
	digestMatches := req.ExpectedDigest == bundle.Digest ||
		(appInstall != nil && appInstall.Snapshot != nil && req.ExpectedDigest == appInstall.Snapshot.Digest)
	if !digestMatches {
		writeError(w, http.StatusConflict, projectbundle.ErrCodeIntegrityMismatch,
			"Bundle digest does not match expectedDigest",
			map[string]interface{}{
				"expectedDigest": escapeBundleControlChars(req.ExpectedDigest),
				"actualDigest":   bundle.Digest,
			})
		return
	}

	// Pin expectedSourceCommit for remote SCM imports so preview -> apply cannot
	// silently advance to a different commit (TOCTOU protection, §4.5, §4.7 S4).
	expectedCommit := strings.TrimSpace(req.ExpectedSourceCommit)
	if sourceCommit != "" {
		if expectedCommit == "" {
			writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError,
				"expectedSourceCommit is required for non-dryRun remote SCM import",
				map[string]interface{}{"field": "expectedSourceCommit"})
			return
		}
		if expectedCommit != sourceCommit {
			writeError(w, http.StatusConflict, projectbundle.ErrCodeIntegrityMismatch,
				"Remote source commit does not match expectedSourceCommit",
				map[string]interface{}{
					"expectedSourceCommit": escapeBundleControlChars(expectedCommit),
					"actualSourceCommit":   sourceCommit,
				})
			return
		}
	} else if expectedCommit != "" {
		writeError(w, http.StatusConflict, projectbundle.ErrCodeIntegrityMismatch,
			"expectedSourceCommit was specified, but the import source did not resolve to a commit SHA",
			map[string]interface{}{
				"expectedSourceCommit": escapeBundleControlChars(expectedCommit),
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

	s.executeProjectImport(ctx, w, userIdent.ID(), bundle, plan, req, importedSettings, bundleSource, sourceCommit, appInstall)
}

func (s *Server) writeRemoteProjectImportFetchError(w http.ResponseWriter, err error) {
	if writeImportRateLimitError(w, err) {
		return
	}
	if writeImportBusyError(w, err) {
		return
	}
	if errors.Is(err, config.ErrImportSourceNotAllowed) {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, err.Error(), nil)
		return
	}
	if errors.Is(err, config.ErrRemoteFetchLimit) {
		writeError(w, http.StatusRequestEntityTooLarge, projectbundle.ErrCodeBundleTooLarge,
			importFetchErrorMessage(err), nil)
		return
	}
	if errors.Is(err, config.ErrRemoteDownloadTimeout) || errors.Is(err, context.DeadlineExceeded) {
		writeError(w, http.StatusGatewayTimeout, "remote_fetch_timeout",
			importFetchErrorMessage(err), nil)
		return
	}
	writeError(w, http.StatusBadRequest, "import_failed", importFetchErrorMessage(err), nil)
}

func hasBundleControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return true
		}
	}
	return false
}

func escapeBundleControlChars(s string) string {
	if !hasBundleControlChars(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			_, _ = fmt.Fprintf(&b, `\x%02x`, r)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

const redactedBundleSource = "<redacted>"

// sanitizeBundleSourceProvenance returns a credential-free, query-free,
// control-character-free provenance string for AnnotationBundleSource and
// audit logs (e.g. "https://github.com/owner/repo/tree/main/bundle@<sha>").
// Inputs that cannot be parsed cleanly through urlredact.HostAndPath fail
// closed to redactedBundleSource.
func sanitizeBundleSourceProvenance(rawURL, sourceCommit string) string {
	clean := strings.TrimSpace(rawURL)
	if clean == "" {
		return "upload"
	}
	if u, ok := urlredact.HostAndPath(clean); ok && u.Scheme != "" && u.Host != "" {
		clean = u.String()
	} else {
		clean = redactedBundleSource
	}
	clean = escapeBundleControlChars(clean)
	const maxURLLen = 512
	if len(clean) > maxURLLen {
		clean = clean[:maxURLLen]
	}
	if sourceCommit != "" {
		return clean + "@" + escapeBundleControlChars(sourceCommit)
	}
	return clean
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

// mergeProjectSettingsOverlay overlays non-zero portable fields from overlay
// onto dst (used when importing a reference bundle whose user-owned settings
// override the referenced application's defaults).
func mergeProjectSettingsOverlay(dst, overlay *hubclient.ProjectSettings) {
	if dst == nil || overlay == nil {
		return
	}
	raw, err := json.Marshal(overlay)
	if err != nil {
		return
	}
	_ = json.Unmarshal(raw, dst)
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
