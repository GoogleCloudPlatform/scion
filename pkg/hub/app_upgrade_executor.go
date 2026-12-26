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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/appsnapshot"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/appbinding"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projecttransfer"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/Masterminds/semver/v3"
)

const (
	// maxBindingHistoryEntries is the maximum number of retained previous
	// snapshots kept in project_app_bindings.history (design-app.md §4.7).
	maxBindingHistoryEntries = 5
)

// ProjectAppUpgradeRequest is the JSON request body for
// POST /api/v1/projects/{id}/app/upgrade.
type ProjectAppUpgradeRequest struct {
	Ref                          string            `json:"ref,omitempty"`
	DryRun                       bool              `json:"dryRun,omitempty"`
	ExpectedRevision             int64             `json:"expectedRevision,omitempty"`
	ExpectedDigest               string            `json:"expectedDigest,omitempty"`
	AcknowledgeExecutableContent bool              `json:"acknowledgeExecutableContent,omitempty"`
	Resolutions                  map[string]string `json:"resolutions,omitempty"`
}

// ProjectAppRollbackRequest is the JSON request body for
// POST /api/v1/projects/{id}/app/rollback.
type ProjectAppRollbackRequest struct {
	ToDigest                     string `json:"toDigest,omitempty"`
	DryRun                       bool   `json:"dryRun,omitempty"`
	ExpectedRevision             int64  `json:"expectedRevision,omitempty"`
	AcknowledgeExecutableContent bool   `json:"acknowledgeExecutableContent,omitempty"`
}

// ProjectAppDetachRequest is the JSON request body for
// POST /api/v1/projects/{id}/app/detach.
type ProjectAppDetachRequest struct {
	ExpectedRevision int64 `json:"expectedRevision,omitempty"`
}

// ProjectAppSyncRequest is the JSON request body for
// POST /api/v1/projects/{id}/app/sync (workstation editable mode, P8.5).
type ProjectAppSyncRequest struct {
	DryRun                       bool              `json:"dryRun,omitempty"`
	ExpectedRevision             int64             `json:"expectedRevision,omitempty"`
	ExpectedDigest               string            `json:"expectedDigest,omitempty"`
	AcknowledgeExecutableContent bool              `json:"acknowledgeExecutableContent,omitempty"`
	Resolutions                  map[string]string `json:"resolutions,omitempty"`
}

// ProjectAppUpgradeResponse is the JSON response for upgrade, rollback, and sync.
type ProjectAppUpgradeResponse struct {
	DryRun            bool                           `json:"dryRun,omitempty"`
	Unchanged         bool                           `json:"unchanged,omitempty"`
	SnapshotDigest    string                         `json:"snapshotDigest"`
	SourceCommit      string                         `json:"sourceCommit,omitempty"`
	ResolvedTemplates []appsnapshot.ResolvedTemplate `json:"resolvedTemplates,omitempty"`
	Plan              *projecttransfer.UpgradePlan   `json:"plan"`
	Binding           *store.ProjectAppBinding       `json:"binding,omitempty"`
}

// ProjectAppDetachResponse is the JSON response for detach.
type ProjectAppDetachResponse struct {
	Detached  bool   `json:"detached"`
	ProjectID string `json:"projectId"`
}

// authorizeProjectAppWrite enforces the shared human-only project-update gate
// for upgrade, rollback, and detach (design-app.md §4.4).
func (s *Server) authorizeProjectAppWrite(w http.ResponseWriter, r *http.Request, projectID string) (*store.Project, UserIdentity, *store.ProjectAppBinding, bool) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return nil, nil, nil, false
	}
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return nil, nil, nil, false
	}
	userIdent, ok := identity.(UserIdentity)
	if !ok {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Project application endpoints require a user identity", nil)
		return nil, nil, nil, false
	}
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return nil, nil, nil, false
	}
	if !s.authorize(w, r, projectResource(project), ActionUpdate) {
		return nil, nil, nil, false
	}
	binding, err := s.appBindingService().GetBinding(ctx, project.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusConflict, "app_not_bound",
				"Project is not bound to a Scion Application", nil)
			return nil, nil, nil, false
		}
		writeErrorFromErr(w, err, "")
		return nil, nil, nil, false
	}
	return project, userIdent, binding, true
}

func decodeStrictJSONBody(w http.ResponseWriter, r *http.Request, allowEmpty bool, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, ErrCodeInvalidRequest,
				"Request body exceeds maximum size limit", nil)
			return false
		}
		BadRequest(w, "Failed to read request body: "+err.Error())
		return false
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		if allowEmpty {
			return true
		}
		BadRequest(w, "Request body is required")
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		BadRequest(w, "Invalid request JSON: "+err.Error())
		return false
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		BadRequest(w, "Invalid request JSON: trailing data")
		return false
	}
	return true
}

// handleProjectAppUpgrade serves POST /api/v1/projects/{id}/app/upgrade.
func (s *Server) handleProjectAppUpgrade(w http.ResponseWriter, r *http.Request, projectID string) {
	project, userIdent, binding, ok := s.authorizeProjectAppWrite(w, r, projectID)
	if !ok {
		return
	}

	var req ProjectAppUpgradeRequest
	if !decodeStrictJSONBody(w, r, true, &req) {
		return
	}

	if binding.SourceKind == store.AppSourceKindLocal {
		if !s.workstation {
			writeError(w, http.StatusForbidden, ErrCodeAppLocalSourceRefused,
				"Local application sources (source_kind=local) are only supported on workstation Hubs", nil)
			return
		}
		writeError(w, http.StatusUnprocessableEntity, ErrCodeAppSourceUnpinnable,
			"Local application bindings are updated via /app/sync (scion project app sync)", nil)
		return
	}
	if binding.SourceKind == store.AppSourceKindUpload || strings.TrimSpace(binding.SourceURL) == "" {
		writeError(w, http.StatusUnprocessableEntity, ErrCodeAppSourceUnpinnable,
			"Uploaded application bindings have no live upgrade source", nil)
		return
	}

	targetRef := strings.TrimSpace(req.Ref)
	if req.Ref != "" {
		if err := validateAppRef(req.Ref); err != nil {
			ValidationError(w, err.Error(), map[string]interface{}{"field": "ref"})
			return
		}
	}
	if targetRef == "" {
		targetRef = binding.Ref
	}
	sourceURL, urlErr := withSourceURLRef(binding.SourceURL, binding.Ref, targetRef)
	if urlErr != nil {
		ValidationError(w, urlErr.Error(), map[string]interface{}{"field": "ref"})
		return
	}
	if s.workstation {
		if !config.IsRemoteURI(sourceURL) {
			BadRequest(w, "sourceUrl must be a remote URI")
			return
		}
	} else if s.refuseImportSource(w, sourceURL) {
		return
	}

	ctx := r.Context()
	fetched, fetchErr := s.fetchSCMForAppUpgrade(ctx, store.TemplateScopeProject, project.ID, binding.SourceURL, binding.Ref, targetRef, sourceURL)
	if fetchErr != nil {
		s.writeRemoteProjectImportFetchError(w, fetchErr)
		return
	}
	defer func() {
		if fetched != nil && fetched.Path != "" {
			_ = os.RemoveAll(fetched.Path)
		}
	}()

	if fetched.Commit == "" {
		writeError(w, http.StatusUnprocessableEntity, ErrCodeAppSourceUnpinnable,
			"Upgrade source did not resolve to a pinned commit SHA", nil)
		return
	}

	rawBundle, rawIdx, readErr := projectbundle.ReadSourceDir(fetched.Path, projectbundle.DefaultSourceLimits())
	if readErr != nil {
		if writeBundleError(w, readErr) {
			return
		}
		BadRequest(w, "Failed to read application source from remote repository")
		return
	}
	defer func() { _ = rawBundle.Close() }()
	if rawBundle.Manifest.Application == nil {
		writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError,
			"Target source does not declare a v1alpha2 application section", nil)
		return
	}

	staged, stageErr := resolveURITemplatesForApp(s, ctx, fetched.Path, rawBundle, rawIdx, projectURITemplateCredFor(s, project.ID))
	if stageErr != nil {
		writeURITemplateStageError(s, w, stageErr)
		return
	}
	defer staged.Cleanup()
	newBundle := staged.Bundle
	newIdx := staged.Index
	newResolved := staged.ResolvedTemplates

	newSnap, snapErr := s.appBindingService().PlanSnapshotWithResolvedTemplates(newBundle, newIdx, newResolved)
	if snapErr != nil {
		slog.Error("app upgrade: failed to plan target snapshot", "project_id", project.ID, "error", snapErr)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to build target snapshot", nil)
		return
	}

	// Reconstruct the currently-bound snapshot from Hub storage (no network fetch).
	oldBundle, oldIdx, oldResolved, oldCleanup, err := s.loadRetainedSnapshotBundle(ctx, binding.Digest)
	if err != nil {
		slog.Error("app upgrade: failed to load current snapshot", "project_id", project.ID, "digest", binding.Digest, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to load current application snapshot", nil)
		return
	}
	defer oldCleanup()

	fromRef := projecttransfer.SnapshotRef{
		Digest:  binding.Digest,
		Commit:  binding.Commit,
		Version: binding.Version,
	}
	toRef := projecttransfer.SnapshotRef{
		Digest:  newSnap.Digest,
		Commit:  fetched.Commit,
		Version: newBundle.Manifest.Metadata.Version,
	}

	facts, err := s.buildUpgradeFacts(ctx, project, fromRef, toRef, req.Resolutions, newSnap.BinaryPaths)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	plan, err := projecttransfer.PlanUpgrade(oldBundle, oldIdx, newBundle, newIdx, facts)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	s.validateUpgradeImportPlan(ctx, newBundle, plan)
	if writeUpgradePlanViolations(w, plan) {
		return
	}

	if req.DryRun {
		writeJSON(w, http.StatusOK, ProjectAppUpgradeResponse{
			DryRun:            true,
			SnapshotDigest:    newSnap.Digest,
			SourceCommit:      fetched.Commit,
			ResolvedTemplates: newResolved,
			Plan:              plan,
		})
		return
	}

	if req.ExpectedRevision <= 0 {
		ValidationError(w, "expectedRevision is required for non-dryRun upgrade", map[string]interface{}{"field": "expectedRevision"})
		return
	}
	if strings.TrimSpace(req.ExpectedDigest) == "" {
		writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError,
			"expectedDigest is required for non-dryRun upgrade", map[string]interface{}{"field": "expectedDigest"})
		return
	}
	if req.ExpectedDigest != newSnap.Digest {
		writeError(w, http.StatusConflict, projectbundle.ErrCodeIntegrityMismatch,
			"Target snapshot digest does not match expectedDigest",
			map[string]interface{}{
				"expectedDigest": escapeBundleControlChars(req.ExpectedDigest),
				"actualDigest":   newSnap.Digest,
			})
		return
	}
	if !s.validateUpgradeApplyPreconditions(w, ctx, project, plan, req.AcknowledgeExecutableContent) {
		return
	}

	// Persist target snapshot blobs & metadata before mutating project rows.
	sanitizedURL := util.StripGitURLCredentials(sourceURL)
	if err := s.appBindingService().PersistSnapshot(ctx, newBundle, newSnap, sanitizedURL, fetched.Commit); err != nil {
		slog.Error("app upgrade: failed to store target snapshot", "project_id", project.ID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to store target application snapshot", nil)
		return
	}

	nextBinding := *binding
	nextBinding.SourceURL = sanitizedURL
	nextBinding.Ref = targetRef
	nextBinding.Commit = fetched.Commit
	nextBinding.Digest = newSnap.Digest
	nextBinding.Name = newBundle.Manifest.Metadata.Name
	nextBinding.Version = newBundle.Manifest.Metadata.Version
	nextBinding.MountName = newBundle.Manifest.Application.EffectiveMountName(newBundle.Manifest.Metadata.Name)
	nextBinding.PathOnPATH = newBundle.Manifest.Application.PathEnabled()
	nextBinding.DefaultsDigest = projecttransfer.ComputeDefaultsDigest(newBundle.Manifest)

	s.executeAppUpgrade(w, ctx, project, userIdent.ID(), binding, &nextBinding,
		req.ExpectedRevision, oldBundle, oldIdx, oldResolved, newBundle, newIdx, newResolved, plan, "project.app.upgrade")
}

// handleProjectAppSync serves POST /api/v1/projects/{id}/app/sync.
// Re-snapshots a workstation-local (source_kind=local) application directory
// from disk into a new immutable read-only snapshot and applies updates through
// the standard upgrade/re-apply path (design-app.md §8 P8.5, §4.10 A2/A6, AC-7).
func (s *Server) handleProjectAppSync(w http.ResponseWriter, r *http.Request, projectID string) {
	project, userIdent, binding, ok := s.authorizeProjectAppWrite(w, r, projectID)
	if !ok {
		return
	}
	if !s.workstation {
		writeError(w, http.StatusForbidden, ErrCodeAppLocalSourceRefused,
			"Local application sync (source_kind=local) is only supported on workstation Hubs", nil)
		return
	}
	if binding.SourceKind != store.AppSourceKindLocal {
		writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError,
			"Only local (source_kind=local) application bindings can be synced from disk", nil)
		return
	}

	var req ProjectAppSyncRequest
	if !decodeStrictJSONBody(w, r, true, &req) {
		return
	}

	localDir, localErr := appbinding.ResolveLocalSourceDir(binding.SourceURL)
	if localErr != nil {
		ValidationError(w, localErr.Error(), map[string]interface{}{"field": "sourceUrl"})
		return
	}

	rawBundle, rawIdx, readErr := projectbundle.ReadSourceDir(localDir, projectbundle.DefaultSourceLimits())
	if readErr != nil {
		if writeBundleError(w, readErr) {
			return
		}
		BadRequest(w, "Failed to read application source from local directory")
		return
	}
	defer func() { _ = rawBundle.Close() }()

	if rawBundle.Manifest.Application == nil {
		writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError,
			"Local source directory does not declare a v1alpha2 application section", nil)
		return
	}

	ctx := r.Context()
	staged, stageErr := resolveURITemplatesForApp(s, ctx, localDir, rawBundle, rawIdx, projectURITemplateCredFor(s, project.ID))
	if stageErr != nil {
		writeURITemplateStageError(s, w, stageErr)
		return
	}
	defer staged.Cleanup()
	newBundle := staged.Bundle
	newIdx := staged.Index
	newResolved := staged.ResolvedTemplates

	newSnap, snapErr := s.appBindingService().PlanSnapshotWithResolvedTemplates(newBundle, newIdx, newResolved)
	if snapErr != nil {
		slog.Error("app sync: failed to plan target snapshot", "project_id", project.ID, "error", snapErr)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to build target snapshot", nil)
		return
	}

	oldBundle, oldIdx, oldResolved, oldCleanup, err := s.loadRetainedSnapshotBundle(ctx, binding.Digest)
	if err != nil {
		slog.Error("app sync: failed to load current snapshot", "project_id", project.ID, "digest", binding.Digest, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to load current application snapshot", nil)
		return
	}
	defer oldCleanup()

	fromRef := projecttransfer.SnapshotRef{
		Digest:  binding.Digest,
		Commit:  binding.Commit,
		Version: binding.Version,
	}
	toRef := projecttransfer.SnapshotRef{
		Digest:  newSnap.Digest,
		Version: newBundle.Manifest.Metadata.Version,
	}

	facts, err := s.buildUpgradeFacts(ctx, project, fromRef, toRef, req.Resolutions, newSnap.BinaryPaths)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	plan, err := projecttransfer.PlanUpgrade(oldBundle, oldIdx, newBundle, newIdx, facts)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	s.validateUpgradeImportPlan(ctx, newBundle, plan)
	if writeUpgradePlanViolations(w, plan) {
		return
	}

	unchanged := newSnap.Digest == binding.Digest && binding.ApplyState == store.AppApplyStateOK

	if req.DryRun {
		writeJSON(w, http.StatusOK, ProjectAppUpgradeResponse{
			DryRun:            true,
			Unchanged:         unchanged,
			SnapshotDigest:    newSnap.Digest,
			ResolvedTemplates: newResolved,
			Plan:              plan,
		})
		return
	}

	if req.ExpectedRevision <= 0 {
		ValidationError(w, "expectedRevision is required for non-dryRun sync", map[string]interface{}{"field": "expectedRevision"})
		return
	}
	if strings.TrimSpace(req.ExpectedDigest) == "" {
		writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError,
			"expectedDigest is required for non-dryRun sync", map[string]interface{}{"field": "expectedDigest"})
		return
	}
	if req.ExpectedDigest != newSnap.Digest {
		writeError(w, http.StatusConflict, projectbundle.ErrCodeIntegrityMismatch,
			"Target snapshot digest does not match expectedDigest",
			map[string]interface{}{
				"expectedDigest": escapeBundleControlChars(req.ExpectedDigest),
				"actualDigest":   newSnap.Digest,
			})
		return
	}

	if unchanged {
		if req.ExpectedRevision != binding.Revision {
			writeError(w, http.StatusConflict, ErrCodeRevisionConflict,
				"Concurrent application modification detected. Refresh and retry.", nil)
			return
		}
		writeJSON(w, http.StatusOK, ProjectAppUpgradeResponse{
			DryRun:         false,
			Unchanged:      true,
			SnapshotDigest: binding.Digest,
			Plan:           plan,
			Binding:        binding,
		})
		return
	}

	if !s.validateUpgradeApplyPreconditions(w, ctx, project, plan, req.AcknowledgeExecutableContent) {
		return
	}

	if err := s.appBindingService().PersistSnapshot(ctx, newBundle, newSnap, localDir, ""); err != nil {
		slog.Error("app sync: failed to store target snapshot", "project_id", project.ID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to store target application snapshot", nil)
		return
	}

	nextBinding := *binding
	nextBinding.SourceKind = store.AppSourceKindLocal
	nextBinding.SourceURL = localDir
	nextBinding.Ref = ""
	nextBinding.Commit = ""
	nextBinding.Digest = newSnap.Digest
	nextBinding.Name = newBundle.Manifest.Metadata.Name
	nextBinding.Version = newBundle.Manifest.Metadata.Version
	nextBinding.MountName = newBundle.Manifest.Application.EffectiveMountName(newBundle.Manifest.Metadata.Name)
	nextBinding.PathOnPATH = newBundle.Manifest.Application.PathEnabled()
	nextBinding.DefaultsDigest = projecttransfer.ComputeDefaultsDigest(newBundle.Manifest)

	s.executeAppUpgrade(w, ctx, project, userIdent.ID(), binding, &nextBinding,
		req.ExpectedRevision, oldBundle, oldIdx, oldResolved, newBundle, newIdx, newResolved, plan, "project.app.sync")
}

// handleProjectAppRollback serves POST /api/v1/projects/{id}/app/rollback.
// Restores a retained snapshot from project_app_bindings.history with zero
// network fetches (design-app.md §4.4, AC-4).
func (s *Server) handleProjectAppRollback(w http.ResponseWriter, r *http.Request, projectID string) {
	project, userIdent, binding, ok := s.authorizeProjectAppWrite(w, r, projectID)
	if !ok {
		return
	}

	var req ProjectAppRollbackRequest
	if !decodeStrictJSONBody(w, r, true, &req) {
		return
	}

	var targetHist *store.AppBindingHistoryEntry
	wantDigest := strings.TrimSpace(req.ToDigest)
	switch {
	case binding.ApplyState != store.AppApplyStateOK && (len(binding.History) == 0 || wantDigest == binding.Digest):
		// Allow repairing a failed/incomplete first upgrade (or explicitly
		// re-applying binding.Digest) per design-app.md §4.4.2.
		targetHist = &store.AppBindingHistoryEntry{
			Digest:  binding.Digest,
			Commit:  binding.Commit,
			Ref:     binding.Ref,
			Version: binding.Version,
		}
	case len(binding.History) == 0:
		writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError,
			"No rollback history is available for this project application", nil)
		return
	case wantDigest == "":
		e := binding.History[0]
		targetHist = &e
	default:
		for i := range binding.History {
			if binding.History[i].Digest == wantDigest {
				e := binding.History[i]
				targetHist = &e
				break
			}
		}
		if targetHist == nil {
			NotFound(w, "rollback target snapshot in binding history")
			return
		}
	}

	ctx := r.Context()
	// Load both current and target snapshots from Hub blob storage — NO network fetch.
	oldBundle, oldIdx, oldResolved, oldCleanup, err := s.loadRetainedSnapshotBundle(ctx, binding.Digest)
	if err != nil {
		slog.Error("app rollback: failed to load current snapshot", "project_id", project.ID, "digest", binding.Digest, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to load current application snapshot", nil)
		return
	}
	defer oldCleanup()

	targetBundle, targetIdx, targetResolved, targetCleanup, err := s.loadRetainedSnapshotBundle(ctx, targetHist.Digest)
	if err != nil {
		slog.Error("app rollback: failed to load target snapshot", "project_id", project.ID, "digest", targetHist.Digest, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to load target rollback snapshot", nil)
		return
	}
	defer targetCleanup()

	targetSnap, snapErr := s.appBindingService().PlanSnapshotWithResolvedTemplates(targetBundle, targetIdx, targetResolved)
	if snapErr != nil {
		slog.Error("app rollback: failed to plan target snapshot", "project_id", project.ID, "error", snapErr)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to verify rollback snapshot", nil)
		return
	}

	fromRef := projecttransfer.SnapshotRef{
		Digest:  binding.Digest,
		Commit:  binding.Commit,
		Version: binding.Version,
	}
	toRef := projecttransfer.SnapshotRef{
		Digest:  targetHist.Digest,
		Commit:  targetHist.Commit,
		Version: targetHist.Version,
	}

	facts, err := s.buildUpgradeFacts(ctx, project, fromRef, toRef, nil, targetSnap.BinaryPaths)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	plan, err := projecttransfer.PlanUpgrade(oldBundle, oldIdx, targetBundle, targetIdx, facts)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	s.validateUpgradeImportPlan(ctx, targetBundle, plan)
	if writeUpgradePlanViolations(w, plan) {
		return
	}

	if req.DryRun {
		writeJSON(w, http.StatusOK, ProjectAppUpgradeResponse{
			DryRun:            true,
			SnapshotDigest:    targetHist.Digest,
			SourceCommit:      targetHist.Commit,
			ResolvedTemplates: targetResolved,
			Plan:              plan,
		})
		return
	}

	if req.ExpectedRevision <= 0 {
		ValidationError(w, "expectedRevision is required for non-dryRun rollback", map[string]interface{}{"field": "expectedRevision"})
		return
	}
	if !s.validateUpgradeApplyPreconditions(w, ctx, project, plan, req.AcknowledgeExecutableContent) {
		return
	}

	nextBinding := *binding
	nextBinding.Ref = targetHist.Ref
	if binding.SourceURL != "" && targetHist.Ref != "" {
		if rewrittenURL, err := withSourceURLRef(binding.SourceURL, binding.Ref, targetHist.Ref); err == nil {
			nextBinding.SourceURL = util.StripGitURLCredentials(rewrittenURL)
		}
	}
	nextBinding.Commit = targetHist.Commit
	nextBinding.Digest = targetHist.Digest
	nextBinding.Name = targetBundle.Manifest.Metadata.Name
	nextBinding.Version = targetBundle.Manifest.Metadata.Version
	nextBinding.MountName = targetBundle.Manifest.Application.EffectiveMountName(targetBundle.Manifest.Metadata.Name)
	nextBinding.PathOnPATH = targetBundle.Manifest.Application.PathEnabled()
	nextBinding.DefaultsDigest = projecttransfer.ComputeDefaultsDigest(targetBundle.Manifest)

	s.executeAppUpgrade(w, ctx, project, userIdent.ID(), binding, &nextBinding,
		req.ExpectedRevision, oldBundle, oldIdx, oldResolved, targetBundle, targetIdx, targetResolved, plan, "project.app.rollback")
}

// handleProjectAppDetach serves POST /api/v1/projects/{id}/app/detach.
// In one transaction it clears managed_by/app_slug on all app rows of the
// project and deletes the binding row (design-app.md §4.4, §4.7).
func (s *Server) handleProjectAppDetach(w http.ResponseWriter, r *http.Request, projectID string) {
	project, userIdent, binding, ok := s.authorizeProjectAppWrite(w, r, projectID)
	if !ok {
		return
	}

	var req ProjectAppDetachRequest
	if !decodeStrictJSONBody(w, r, true, &req) {
		return
	}
	if req.ExpectedRevision <= 0 {
		ValidationError(w, "expectedRevision is required for detach", map[string]interface{}{"field": "expectedRevision"})
		return
	}

	ctx := r.Context()
	if err := s.store.DetachProjectApp(ctx, project.ID, req.ExpectedRevision); err != nil {
		if errors.Is(err, store.ErrRevisionConflict) {
			writeError(w, http.StatusConflict, ErrCodeRevisionConflict,
				"The application binding was modified concurrently. Refresh and retry.", nil)
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "project app binding")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	slog.InfoContext(ctx, "audit: project.app.detach",
		"event", "project.app.detach",
		"project_id", project.ID,
		"actor_id", userIdent.ID(),
		"app_name", binding.Name,
		"from_commit", binding.Commit,
		"from_digest", binding.Digest,
	)

	writeJSON(w, http.StatusOK, ProjectAppDetachResponse{
		Detached:  true,
		ProjectID: project.ID,
	})
}

// validateUpgradeImportPlan runs the server-side S6/S7 Hub validators on
// plan.ImportPlan (matching install-time validateImportPlan, A5) and appends
// any newly recorded violations onto plan.Violations. Project-scope
// manage_pre_start_hooks authz stays in validateUpgradeApplyPreconditions so
// upgrades that leave an existing hook unchanged are not blocked.
func (s *Server) validateUpgradeImportPlan(
	ctx context.Context,
	targetBundle *projectbundle.Bundle,
	plan *projecttransfer.UpgradePlan,
) {
	if plan == nil || plan.ImportPlan == nil {
		return
	}
	ip := plan.ImportPlan
	before := len(ip.Violations)
	s.validatePlannedTemplates(ctx, targetBundle, ip)
	s.validatePlannedHarnessConfigs(ctx, targetBundle, ip)
	s.validatePlannedSkills(ip)
	s.validatePlannedSkillInjections(ip)
	s.validatePlannedEnvAndSecrets(ip)
	s.validatePlannedPreStartHookContent(ip)
	s.validateAndPrepareImportedSettings(ip)
	if len(ip.Violations) > before {
		plan.Violations = append(plan.Violations, ip.Violations[before:]...)
	}
}

func writeUpgradePlanViolations(w http.ResponseWriter, plan *projecttransfer.UpgradePlan) bool {
	if plan == nil || len(plan.Violations) == 0 {
		return false
	}
	// Surface mount-name collision with its dedicated 409 error code.
	for _, v := range plan.Violations {
		if v.Code == ErrCodeAppMountNameConflict {
			writeError(w, http.StatusConflict, ErrCodeAppMountNameConflict, v.Message,
				map[string]interface{}{"violations": plan.Violations})
			return true
		}
	}
	writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError,
		"Upgrade plan failed validation checks",
		map[string]interface{}{"violations": plan.Violations})
	return true
}

func (s *Server) validateUpgradeApplyPreconditions(
	w http.ResponseWriter,
	ctx context.Context,
	project *store.Project,
	plan *projecttransfer.UpgradePlan,
	ackExec bool,
) bool {
	if len(plan.Conflicts) > 0 {
		writeError(w, http.StatusConflict, errCodeImportConflicts,
			"Upgrade plan contains unresolved naming conflicts",
			map[string]interface{}{"conflicts": plan.Conflicts})
		return false
	}
	if writeUpgradePlanViolations(w, plan) {
		return false
	}
	if plan.RequiresAcknowledgement() && !ackExec {
		writeError(w, http.StatusUnprocessableEntity, errCodeAcknowledgementRequired,
			"Upgrade contains executable content changes that must be acknowledged (set acknowledgeExecutableContent: true)",
			map[string]interface{}{"executableChanges": plan.ExecutableChanges})
		return false
	}
	// Any pre-start hook change (add, update, or remove) requires the same
	// interactive session + project.manage_pre_start_hooks permission as direct
	// hook writes (bypassing refuseAppManaged since upgrade owns app hooks).
	for _, ec := range plan.ExecutableChanges {
		if ec.Kind == "pre_start_hook" {
			userIdent, ok := s.requireSessionCredentialFor(w, ctx, authzop.ReasonGovernancePending)
			if !ok {
				return false
			}
			if !s.authzService.CheckAccess(ctx, userIdent, projectResource(project), ActionManagePreStartHooks).Allowed {
				Forbidden(w)
				return false
			}
			break
		}
	}
	return true
}

func (s *Server) loadRetainedSnapshotBundle(ctx context.Context, digest string) (*projectbundle.Bundle, projectbundle.Index, []appsnapshot.ResolvedTemplate, func(), error) {
	stor := s.GetStorage()
	if stor == nil {
		return nil, projectbundle.Index{}, nil, func() {}, fmt.Errorf("blob storage is not configured")
	}
	tmpDir, err := os.MkdirTemp("", "scion-app-snap-*")
	if err != nil {
		return nil, projectbundle.Index{}, nil, func() {}, err
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }
	manifest, err := appsnapshot.ExtractToDir(ctx, stor, s.HubID(), digest, tmpDir)
	if err != nil {
		cleanup()
		return nil, projectbundle.Index{}, nil, func() {}, err
	}
	b, idx, err := projectbundle.ReadSourceDirWithOptions(
		tmpDir,
		projectbundle.DefaultSourceLimits(),
		projectbundle.SourceReadOptions{MaterializedURITemplates: true},
	)
	if err != nil {
		cleanup()
		return nil, projectbundle.Index{}, nil, func() {}, err
	}
	return b, idx, manifest.ResolvedTemplates, func() {
		_ = b.Close()
		cleanup()
	}, nil
}

func (s *Server) buildUpgradeFacts(
	ctx context.Context,
	project *store.Project,
	fromRef, toRef projecttransfer.SnapshotRef,
	resolutions map[string]string,
	newBinaryPaths []string,
) (projecttransfer.UpgradeFacts, error) {
	targetFacts := s.buildImportTargetFacts(ctx)

	currentSettings := make(map[string]string)
	for annKey, val := range project.Annotations {
		if sp, ok := projecttransfer.ClassifyProjectSetting(annKey); ok && sp.Portable && sp.APIKey != "" {
			currentSettings[sp.APIKey] = val
		}
	}

	envList, err := s.store.ListEnvVars(ctx, store.EnvVarFilter{
		Scope:   store.ScopeProject,
		ScopeID: project.ID,
	})
	if err != nil {
		return projecttransfer.UpgradeFacts{}, err
	}
	currentEnv := make(map[string]projecttransfer.ExistingEnvVar, len(envList))
	for _, ev := range envList {
		val := ev.Value
		if ev.Sensitive {
			val = ""
		}
		currentEnv[ev.Key] = projecttransfer.ExistingEnvVar{
			Value:     val,
			ManagedBy: ev.ManagedBy,
			Sensitive: ev.Sensitive,
		}
	}

	tmplRes, err := s.store.ListTemplates(ctx, store.TemplateFilter{
		Scope:   store.TemplateScopeProject,
		ScopeID: project.ID,
	}, store.ListOptions{Limit: 1000})
	if err != nil {
		return projecttransfer.UpgradeFacts{}, err
	}
	existingTemplates := make([]projecttransfer.ExistingRow, 0, len(tmplRes.Items))
	for _, t := range tmplRes.Items {
		existingTemplates = append(existingTemplates, projecttransfer.ExistingRow{
			Slug:        t.Slug,
			AppSlug:     t.AppSlug,
			ManagedBy:   t.ManagedBy,
			ContentHash: hashStoreTemplateFiles(t.Files),
		})
	}

	hcRes, err := s.store.ListHarnessConfigs(ctx, store.HarnessConfigFilter{
		Scope:   store.HarnessConfigScopeProject,
		ScopeID: project.ID,
	}, store.ListOptions{Limit: 1000})
	if err != nil {
		return projecttransfer.UpgradeFacts{}, err
	}
	existingHCs := make([]projecttransfer.ExistingRow, 0, len(hcRes.Items))
	for _, hc := range hcRes.Items {
		existingHCs = append(existingHCs, projecttransfer.ExistingRow{
			Slug:        hc.Slug,
			AppSlug:     hc.AppSlug,
			ManagedBy:   hc.ManagedBy,
			ContentHash: hashStoreTemplateFiles(hc.Files),
		})
	}

	skillRes, err := s.store.ListSkills(ctx, store.SkillFilter{
		Scope:   store.SkillScopeProject,
		ScopeID: project.ID,
	}, store.ListOptions{Limit: 1000})
	if err != nil {
		return projecttransfer.UpgradeFacts{}, err
	}
	existingSkills := make([]projecttransfer.ExistingRow, 0, len(skillRes.Items))
	for _, sk := range skillRes.Items {
		var skillHash string
		if sk.ManagedBy != store.ManagedByApp {
			if vRes, vErr := s.store.ListSkillVersions(ctx, sk.ID, store.SkillVersionFilter{}, store.ListOptions{Limit: 1000}); vErr == nil && vRes != nil {
				vers := make([]projecttransfer.SkillVersionHash, 0, len(vRes.Items))
				for _, v := range vRes.Items {
					vers = append(vers, projecttransfer.SkillVersionHash{
						Version: v.Version,
						Files:   storeTemplateFilesToHashes(v.Files),
					})
				}
				skillHash = projecttransfer.HashSkillVersions(vers)
			}
		}
		existingSkills = append(existingSkills, projecttransfer.ExistingRow{
			Slug:        sk.Slug,
			AppSlug:     sk.AppSlug,
			ManagedBy:   sk.ManagedBy,
			ContentHash: skillHash,
		})
	}

	hooks, err := s.store.ListProjectPreStartHooks(ctx, project.ID)
	if err != nil {
		return projecttransfer.UpgradeFacts{}, err
	}
	existingHooks := make([]projecttransfer.ExistingRow, 0, len(hooks))
	for _, h := range hooks {
		sum := sha256.Sum256([]byte(h.Script))
		existingHooks = append(existingHooks, projecttransfer.ExistingRow{
			Slug:        h.Slug,
			AppSlug:     h.AppSlug,
			ManagedBy:   h.ManagedBy,
			ContentHash: hex.EncodeToString(sum[:]),
			Active:      h.Status == store.ProjectPreStartHookStatusActive,
		})
	}

	effectiveSharedDirs := project.SharedDirs
	if len(effectiveSharedDirs) == 0 {
		effectiveSharedDirs = s.defaultProjectSharedDirs()
	}
	sharedDirNames := make([]string, 0, len(effectiveSharedDirs))
	for _, sd := range effectiveSharedDirs {
		if sd.Name != "" {
			sharedDirNames = append(sharedDirNames, sd.Name)
		}
	}

	agentRes, err := s.store.ListAgents(ctx, store.AgentFilter{ProjectID: project.ID}, store.ListOptions{Limit: 1000})
	if err != nil {
		return projecttransfer.UpgradeFacts{}, err
	}
	var affectedAgents []string
	for _, ag := range agentRes.Items {
		if !ag.DeletedAt.IsZero() {
			continue
		}
		if ag.AppliedConfig == nil || ag.AppliedConfig.AppDigest != toRef.Digest {
			affectedAgents = append(affectedAgents, ag.ID)
		}
	}

	return projecttransfer.UpgradeFacts{
		TargetFacts:            targetFacts,
		From:                   fromRef,
		To:                     toRef,
		HubMaxRole:             s.hubAgentDefaults().DefaultMaxAgentRole,
		CurrentSettings:        currentSettings,
		CurrentEnvVars:         currentEnv,
		ExistingTemplates:      existingTemplates,
		ExistingHarnessConfigs: existingHCs,
		ExistingSkills:         existingSkills,
		ExistingPreStartHooks:  existingHooks,
		SharedDirNames:         sharedDirNames,
		AffectedAgents:         affectedAgents,
		Resolutions:            resolutions,
		NewBinaryPaths:         newBinaryPaths,
	}, nil
}

// executeAppUpgrade performs the two-phase CAS upgrade/rollback with
// re-apply-old-snapshot compensation on error (design-app.md §4.4.2).
func (s *Server) executeAppUpgrade(
	w http.ResponseWriter,
	ctx context.Context,
	project *store.Project,
	callerID string,
	oldBinding *store.ProjectAppBinding,
	nextBinding *store.ProjectAppBinding,
	expectedRevision int64,
	oldBundle *projectbundle.Bundle,
	oldIdx projectbundle.Index,
	oldResolved []appsnapshot.ResolvedTemplate,
	targetBundle *projectbundle.Bundle,
	targetIdx projectbundle.Index,
	targetResolved []appsnapshot.ResolvedTemplate,
	plan *projecttransfer.UpgradePlan,
	eventName string,
) {
	// CAS #1: transition apply_state -> applying on expectedRevision.
	applying := *oldBinding
	applying.ApplyState = store.AppApplyStateApplying
	applying.UpdatedBy = callerID
	locked, casErr := s.store.UpdateProjectAppBindingCAS(ctx, &applying, expectedRevision)
	if casErr != nil {
		if errors.Is(casErr, store.ErrRevisionConflict) {
			writeError(w, http.StatusConflict, ErrCodeRevisionConflict,
				"Concurrent application upgrade or modification detected. Refresh and retry.", nil)
			return
		}
		writeErrorFromErr(w, casErr, "")
		return
	}
	currentRev := locked.Revision

	applyErr := s.applyAppSnapshotToProject(ctx, project, targetBundle, plan, targetResolved, callerID)
	if applyErr != nil {
		slog.Error("app upgrade: apply failed; starting re-apply compensation",
			"project_id", project.ID, "from_digest", oldBinding.Digest, "to_digest", nextBinding.Digest, "error", applyErr)

		// Compensation: re-apply the retained old snapshot through the same code path.
		compCtx := context.WithoutCancel(ctx)
		compErr := s.compensateAppUpgrade(compCtx, project.ID, callerID, oldBinding, targetBundle, targetIdx, oldBundle, oldIdx, oldResolved)

		settled := *oldBinding
		settled.UpdatedBy = callerID
		if compErr == nil {
			settled.ApplyState = store.AppApplyStateOK
		} else {
			slog.Error("app upgrade: re-apply compensation also failed; marking binding failed",
				"project_id", project.ID, "digest", oldBinding.Digest, "error", compErr)
			settled.ApplyState = store.AppApplyStateFailed
		}
		if _, settleErr := s.store.UpdateProjectAppBindingCAS(compCtx, &settled, currentRev); settleErr != nil {
			slog.Error("app upgrade: failed to update binding state after apply failure",
				"project_id", project.ID, "target_state", settled.ApplyState, "error", settleErr)
		}

		msg := "Application upgrade failed and was rolled back to the previous snapshot: " + applyErr.Error()
		if compErr != nil {
			msg = "Application upgrade failed and compensation also failed (apply_state=failed; retry upgrade or rollback): " + applyErr.Error()
		}
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, msg, map[string]interface{}{
			"applyState": settled.ApplyState,
			"digest":     oldBinding.Digest,
		})
		return
	}

	// Build updated history (newest first, capped at maxBindingHistoryEntries).
	// Skip appending when repairing the same digest (self-repair rollback) to
	// avoid duplicating the current digest in history.
	nextBinding.ApplyState = store.AppApplyStateOK
	nextBinding.UpdatedBy = callerID
	if oldBinding.Digest != nextBinding.Digest {
		nextBinding.History = appendBindingHistory(oldBinding.History, store.AppBindingHistoryEntry{
			Digest:  oldBinding.Digest,
			Commit:  oldBinding.Commit,
			Ref:     oldBinding.Ref,
			Version: oldBinding.Version,
			At:      time.Now().UTC().Truncate(time.Microsecond),
			By:      callerID,
		})
	} else {
		nextBinding.History = oldBinding.History
	}

	finalBinding, commitErr := s.store.UpdateProjectAppBindingCAS(context.WithoutCancel(ctx), nextBinding, currentRev)
	if commitErr != nil {
		if errors.Is(commitErr, store.ErrRevisionConflict) {
			writeError(w, http.StatusConflict, ErrCodeRevisionConflict,
				"Application binding was modified concurrently during apply.", nil)
			return
		}
		writeErrorFromErr(w, commitErr, "")
		return
	}

	if eventName == "" {
		eventName = "project.app.upgrade"
	}
	hookChanged, binChanged := execChangeFlags(plan.ExecutableChanges)
	slog.InfoContext(ctx, "audit: "+eventName,
		"event", eventName,
		"project_id", project.ID,
		"actor_id", callerID,
		"app_name", finalBinding.Name,
		"app_version", finalBinding.Version,
		"from_commit", oldBinding.Commit,
		"to_commit", finalBinding.Commit,
		"from_digest", oldBinding.Digest,
		"to_digest", finalBinding.Digest,
		"hook_changed", hookChanged,
		"bin_changed", binChanged,
	)

	writeJSON(w, http.StatusOK, ProjectAppUpgradeResponse{
		DryRun:            false,
		SnapshotDigest:    finalBinding.Digest,
		SourceCommit:      finalBinding.Commit,
		ResolvedTemplates: targetResolved,
		Plan:              plan,
		Binding:           finalBinding,
	})
}

func (s *Server) compensateAppUpgrade(
	ctx context.Context,
	projectID, callerID string,
	oldBinding *store.ProjectAppBinding,
	failedBundle *projectbundle.Bundle,
	failedIdx projectbundle.Index,
	oldBundle *projectbundle.Bundle,
	oldIdx projectbundle.Index,
	oldResolved []appsnapshot.ResolvedTemplate,
) error {
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		return err
	}
	oldRef := projecttransfer.SnapshotRef{
		Digest:  oldBinding.Digest,
		Commit:  oldBinding.Commit,
		Version: oldBinding.Version,
	}
	facts, err := s.buildUpgradeFacts(ctx, project, projecttransfer.SnapshotRef{}, oldRef, nil, nil)
	if err != nil {
		return err
	}
	compPlan, err := projecttransfer.PlanUpgrade(failedBundle, failedIdx, oldBundle, oldIdx, facts)
	if err != nil {
		return err
	}
	return s.applyAppSnapshotToProject(ctx, project, oldBundle, compPlan, oldResolved, callerID)
}

// applyAppSnapshotToProject applies all six resource kinds + three-way merged
// portable settings and env vars for a target UpgradePlan (design-app.md §4.4.2).
func (s *Server) applyAppSnapshotToProject(
	ctx context.Context,
	project *store.Project,
	bundle *projectbundle.Bundle,
	plan *projecttransfer.UpgradePlan,
	resolvedTemplates []appsnapshot.ResolvedTemplate,
	callerID string,
) error {
	ip := plan.ImportPlan
	if ip == nil {
		return fmt.Errorf("upgrade plan has no target import plan")
	}

	// 1. Harness configs
	if err := s.upgradeProjectHarnessConfigs(ctx, project, bundle, ip.HarnessConfigs, callerID); err != nil {
		return fmt.Errorf("harness configs: %w", err)
	}

	// 2. Templates
	if err := s.upgradeProjectTemplates(ctx, project, bundle, ip.Templates, resolvedTemplates, callerID); err != nil {
		return fmt.Errorf("templates: %w", err)
	}

	// 3. Skills
	if err := s.upgradeProjectSkills(ctx, project, bundle, ip.Skills, callerID); err != nil {
		return fmt.Errorf("skills: %w", err)
	}

	// 4. Skill injections (union of new app injections + existing user injections)
	if err := s.upgradeProjectSkillInjections(ctx, project.ID, ip.SkillInjections, callerID); err != nil {
		return fmt.Errorf("skill injections: %w", err)
	}

	// 5. Pre-start hook
	if err := s.upgradeProjectPreStartHook(ctx, project.ID, ip.PreStartHook, callerID); err != nil {
		return fmt.Errorf("pre-start hook: %w", err)
	}

	// 6. Non-sensitive env vars (three-way merge)
	if err := s.upgradeProjectEnvVars(ctx, project.ID, ip.EnvVars, plan.EnvValues, callerID); err != nil {
		return fmt.Errorf("env vars: %w", err)
	}

	// 7. Portable settings (three-way merge)
	if err := s.upgradeProjectSettings(ctx, project, plan.Settings); err != nil {
		return fmt.Errorf("settings: %w", err)
	}

	return nil
}

func (s *Server) upgradeProjectHarnessConfigs(
	ctx context.Context,
	project *store.Project,
	bundle *projectbundle.Bundle,
	planned []projecttransfer.PlannedHarnessConfig,
	callerID string,
) error {
	existingRes, err := s.store.ListHarnessConfigs(ctx, store.HarnessConfigFilter{
		Scope:   store.HarnessConfigScopeProject,
		ScopeID: project.ID,
	}, store.ListOptions{Limit: 1000})
	if err != nil {
		return err
	}
	appByAppSlug := make(map[string]*store.HarnessConfig)
	for i := range existingRes.Items {
		hc := existingRes.Items[i]
		if hc.ManagedBy == store.ManagedByApp {
			key := hc.AppSlug
			if key == "" {
				key = hc.Slug
			}
			appByAppSlug[key] = &hc
		}
	}

	stor := s.GetStorage()
	if len(planned) > 0 && stor == nil {
		return errHarnessConfigStorageNotConfigured
	}

	seen := make(map[string]bool, len(planned))
	for _, phc := range planned {
		origSlug := phc.OriginalSlug
		if origSlug == "" {
			origSlug = phc.Entry.Slug
		}
		seen[origSlug] = true

		existing, isUpdate := appByAppSlug[origSlug]
		var target *store.HarnessConfig
		if isUpdate {
			cp := *existing
			if phc.Entry.Name != "" {
				cp.Name = phc.Entry.Name
			}
			cp.DisplayName = phc.Entry.DisplayName
			cp.Description = phc.Entry.Description
			cp.UpdatedBy = callerID
			target = &cp
		} else {
			name := phc.Entry.Name
			if name == "" {
				name = phc.Entry.Slug
			}
			target = &store.HarnessConfig{
				ID:          api.NewUUID(),
				Name:        name,
				Slug:        phc.Entry.Slug,
				DisplayName: phc.Entry.DisplayName,
				Description: phc.Entry.Description,
				Scope:       store.HarnessConfigScopeProject,
				ScopeID:     project.ID,
				Status:      store.HarnessConfigStatusActive,
				CreatedBy:   callerID,
				Layout:      store.HarnessConfigLayoutBlobs,
				ManagedBy:   store.ManagedByApp,
			}
			if phc.OriginalSlug != "" {
				target.AppSlug = phc.OriginalSlug
			}
			storagePath := s.harnessConfigBlobStoragePath(target)
			target.StoragePath = storagePath
			target.StorageBucket = stor.Bucket()
			target.StorageURI = storage.StorageURIForPath(storageProviderOf(stor), stor.Bucket(), storagePath)
		}

		prefix := phc.Entry.Path + "/"
		nextFiles := make([]store.TemplateFile, 0, len(phc.Files))
		written := make(map[string]bool, len(phc.Files))
		for _, fe := range phc.Files {
			data, err := bundle.ReadFile(fe.Path)
			if err != nil {
				return fmt.Errorf("read bundle file %q: %w", fe.Path, err)
			}
			blobPath := templateBlobPath(target.StoragePath, fe.SHA256)
			if !written[blobPath] {
				if _, err := stor.Upload(ctx, blobPath, bytes.NewReader(data), storage.UploadOptions{
					ContentType: "application/octet-stream",
				}); err != nil {
					return fmt.Errorf("upload harness config %q blob %q: %w", phc.Entry.Slug, fe.Path, err)
				}
				written[blobPath] = true
			}
			nextFiles = append(nextFiles, store.TemplateFile{
				Path: strings.TrimPrefix(fe.Path, prefix),
				Size: fe.Size,
				Hash: "sha256:" + fe.SHA256,
				Mode: fe.Mode,
			})
		}

		if err := s.commitHarnessConfigFiles(ctx, target, nextFiles, harnessConfigCommitOpts{
			create:  !isUpdate,
			written: written,
		}); err != nil {
			return err
		}
	}

	// Remove app-managed harness configs no longer in target.
	for appSlug, hc := range appByAppSlug {
		if seen[appSlug] {
			continue
		}
		if err := s.store.DeleteHarnessConfig(ctx, hc.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return nil
}

func (s *Server) upgradeProjectTemplates(
	ctx context.Context,
	project *store.Project,
	bundle *projectbundle.Bundle,
	planned []projecttransfer.PlannedTemplate,
	resolvedTemplates []appsnapshot.ResolvedTemplate,
	callerID string,
) error {
	resolvedBySlug := resolvedTemplateBySlug(resolvedTemplates)
	existingRes, err := s.store.ListTemplates(ctx, store.TemplateFilter{
		Scope:   store.TemplateScopeProject,
		ScopeID: project.ID,
	}, store.ListOptions{Limit: 1000})
	if err != nil {
		return err
	}
	appByAppSlug := make(map[string]*store.Template)
	for i := range existingRes.Items {
		t := existingRes.Items[i]
		if t.ManagedBy == store.ManagedByApp {
			key := t.AppSlug
			if key == "" {
				key = t.Slug
			}
			appByAppSlug[key] = &t
		}
	}

	stor := s.GetStorage()
	if len(planned) > 0 && stor == nil {
		return errTemplateStorageNotConfigured
	}

	seen := make(map[string]bool, len(planned))
	for _, pt := range planned {
		origSlug := pt.OriginalSlug
		if origSlug == "" {
			origSlug = pt.Entry.Slug
		}
		seen[origSlug] = true

		existing, isUpdate := appByAppSlug[origSlug]
		var target *store.Template
		if isUpdate {
			cp := *existing
			if pt.Entry.Name != "" {
				cp.Name = pt.Entry.Name
			}
			cp.DisplayName = pt.Entry.DisplayName
			cp.Description = pt.Entry.Description
			cp.UpdatedBy = callerID
			target = &cp
		} else {
			name := pt.Entry.Name
			if name == "" {
				name = pt.Entry.Slug
			}
			target = &store.Template{
				ID:          api.NewUUID(),
				Name:        name,
				Slug:        pt.Entry.Slug,
				DisplayName: pt.Entry.DisplayName,
				Description: pt.Entry.Description,
				Scope:       store.TemplateScopeProject,
				ScopeID:     project.ID,
				Status:      store.TemplateStatusActive,
				CreatedBy:   callerID,
				Layout:      store.TemplateLayoutBlobs,
				ManagedBy:   store.ManagedByApp,
			}
			if pt.OriginalSlug != "" {
				target.AppSlug = pt.OriginalSlug
			}
			storagePath := s.templateBlobStoragePath(target)
			target.StoragePath = storagePath
			target.StorageBucket = stor.Bucket()
			target.StorageURI = storage.StorageURIForPath(storageProviderOf(stor), stor.Bucket(), storagePath)
		}

		sourceCommit := ""
		if rt, ok := resolvedBySlug[origSlug]; ok {
			target.SourceURL = rt.URI
			sourceCommit = rt.Commit
		} else {
			target.SourceURL = ""
		}

		prefix := pt.Entry.EffectivePath() + "/"
		nextFiles := make([]store.TemplateFile, 0, len(pt.Files))
		written := make(map[string]bool, len(pt.Files))
		for _, fe := range pt.Files {
			var (
				data   []byte
				err    error
				shaHex = fe.SHA256
				size   = fe.Size
			)
			if override, hasOverride := pt.FileOverrides[fe.Path]; hasOverride {
				data = override
				sum := sha256.Sum256(data)
				shaHex = hex.EncodeToString(sum[:])
				size = int64(len(data))
			} else {
				data, err = bundle.ReadFile(fe.Path)
				if err != nil {
					return fmt.Errorf("read bundle file %q: %w", fe.Path, err)
				}
			}
			blobPath := templateBlobPath(target.StoragePath, shaHex)
			if !written[blobPath] {
				if _, err := stor.Upload(ctx, blobPath, bytes.NewReader(data), storage.UploadOptions{
					ContentType: "application/octet-stream",
				}); err != nil {
					return fmt.Errorf("upload template %q blob %q: %w", pt.Entry.Slug, fe.Path, err)
				}
				written[blobPath] = true
			}
			nextFiles = append(nextFiles, store.TemplateFile{
				Path: strings.TrimPrefix(fe.Path, prefix),
				Size: size,
				Hash: "sha256:" + shaHex,
				Mode: fe.Mode,
			})
		}

		if err := s.commitTemplateFiles(ctx, target, nextFiles, commitOpts{
			create:          !isUpdate,
			written:         written,
			setSourceCommit: true,
			sourceCommit:    sourceCommit,
		}); err != nil {
			return err
		}
	}

	// Remove app-managed templates no longer in target.
	for appSlug, t := range appByAppSlug {
		if seen[appSlug] {
			continue
		}
		if err := s.store.DeleteTemplate(ctx, t.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return nil
}

func (s *Server) upgradeProjectSkills(
	ctx context.Context,
	project *store.Project,
	bundle *projectbundle.Bundle,
	planned []projecttransfer.PlannedSkill,
	callerID string,
) error {
	existingRes, err := s.store.ListSkills(ctx, store.SkillFilter{
		Scope:   store.SkillScopeProject,
		ScopeID: project.ID,
	}, store.ListOptions{Limit: 1000})
	if err != nil {
		return err
	}
	appByAppSlug := make(map[string]*store.Skill)
	for i := range existingRes.Items {
		sk := existingRes.Items[i]
		if sk.ManagedBy == store.ManagedByApp {
			key := sk.AppSlug
			if key == "" {
				key = sk.Slug
			}
			appByAppSlug[key] = &sk
		}
	}

	stor := s.GetStorage()
	if len(planned) > 0 && stor == nil {
		return errors.New("storage not configured")
	}

	seen := make(map[string]bool, len(planned))
	for _, ps := range planned {
		seen[ps.Entry.Slug] = true
		skill, exists := appByAppSlug[ps.Entry.Slug]
		if !exists {
			name := ps.Entry.Name
			if name == "" {
				name = ps.Entry.Slug
			}
			storagePath := storage.SkillStoragePath(s.HubID(), store.SkillScopeProject, project.ID, ps.Entry.Slug)
			skill = &store.Skill{
				ID:            api.NewUUID(),
				Name:          name,
				Slug:          ps.Entry.Slug,
				Description:   ps.Entry.Description,
				Scope:         store.SkillScopeProject,
				ScopeID:       project.ID,
				Tags:          append([]string(nil), ps.Entry.Tags...),
				OwnerID:       callerID,
				CreatedBy:     callerID,
				UpdatedBy:     callerID,
				StoragePath:   storagePath,
				StorageBucket: stor.Bucket(),
				StorageURI:    storage.StorageURIForPath(storageProviderOf(stor), stor.Bucket(), storagePath),
				ManagedBy:     store.ManagedByApp,
			}
			if err := s.store.CreateSkill(ctx, skill); err != nil {
				return fmt.Errorf("create skill %q: %w", ps.Entry.Slug, err)
			}
		} else {
			skill.Description = ps.Entry.Description
			skill.Tags = append([]string(nil), ps.Entry.Tags...)
			skill.UpdatedBy = callerID
			if err := s.store.UpdateSkill(ctx, skill); err != nil {
				return fmt.Errorf("update skill %q: %w", ps.Entry.Slug, err)
			}
		}

		targetVersions := make(map[string]bool, len(ps.Versions))
		for _, pv := range ps.Versions {
			targetVersions[pv.Entry.Version] = true
			if _, err := semver.NewVersion(pv.Entry.Version); err != nil {
				return fmt.Errorf("skill %q version %q is not valid semver: %w", ps.Entry.Slug, pv.Entry.Version, err)
			}
			prefix := pv.Entry.Path + "/"
			manifest := make([]store.TemplateFile, 0, len(pv.Files))
			for _, fe := range pv.Files {
				rel := strings.TrimPrefix(fe.Path, prefix)
				data, err := bundle.ReadFile(fe.Path)
				if err != nil {
					return fmt.Errorf("read skill file %q: %w", fe.Path, err)
				}
				objectPath := skill.StoragePath + "/" + pv.Entry.Version + "/" + rel
				if _, err := stor.Upload(ctx, objectPath, bytes.NewReader(data), storage.UploadOptions{}); err != nil {
					return fmt.Errorf("upload skill %q version %q file %q: %w", ps.Entry.Slug, pv.Entry.Version, rel, err)
				}
				manifest = append(manifest, store.TemplateFile{
					Path: rel,
					Size: int64(len(data)),
					Hash: transfer.HashBytes(data),
					Mode: fe.Mode,
				})
			}

			existingVer, verErr := s.store.GetSkillVersionByNumber(ctx, skill.ID, pv.Entry.Version)
			if verErr != nil && !errors.Is(verErr, store.ErrNotFound) {
				return verErr
			}
			if existingVer == nil {
				sv := &store.SkillVersion{
					ID:          api.NewUUID(),
					SkillID:     skill.ID,
					Version:     pv.Entry.Version,
					Status:      store.SkillVersionStatusDraft,
					PublisherID: callerID,
				}
				if err := s.store.CreateSkillVersion(ctx, sv); err != nil {
					return fmt.Errorf("create skill %q version %q: %w", ps.Entry.Slug, pv.Entry.Version, err)
				}
				existingVer = sv
			}
			existingVer.Status = store.SkillVersionStatusPublished
			existingVer.Files = manifest
			existingVer.ContentHash = computeSkillContentHash(manifest)
			if err := s.store.UpdateSkillVersion(ctx, existingVer); err != nil {
				return fmt.Errorf("publish skill %q version %q: %w", ps.Entry.Slug, pv.Entry.Version, err)
			}
		}

		// Remove any existing SkillVersion rows absent from the target snapshot
		// so rollback and compensation never leave newer versions published (AC-4).
		existingVersions, listErr := s.store.ListSkillVersions(ctx, skill.ID, store.SkillVersionFilter{}, store.ListOptions{Limit: 1000})
		if listErr != nil {
			return fmt.Errorf("list skill %q versions: %w", ps.Entry.Slug, listErr)
		}
		for i := range existingVersions.Items {
			v := existingVersions.Items[i]
			if !targetVersions[v.Version] {
				if v.Status != store.SkillVersionStatusDraft {
					v.Status = store.SkillVersionStatusDraft
					if updErr := s.store.UpdateSkillVersion(ctx, &v); updErr != nil && !errors.Is(updErr, store.ErrNotFound) {
						return fmt.Errorf("demote stale skill %q version %q: %w", ps.Entry.Slug, v.Version, updErr)
					}
				}
				if delErr := s.store.DeleteSkillVersion(ctx, v.ID); delErr != nil && !errors.Is(delErr, store.ErrNotFound) {
					return fmt.Errorf("delete stale skill %q version %q: %w", ps.Entry.Slug, v.Version, delErr)
				}
			}
		}
	}

	for appSlug, sk := range appByAppSlug {
		if seen[appSlug] {
			continue
		}
		if err := s.store.PurgeSkill(ctx, sk.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return nil
}

func (s *Server) upgradeProjectSkillInjections(
	ctx context.Context,
	projectID string,
	planned []projectbundle.SkillInjectionEntry,
	callerID string,
) error {
	existing, err := s.store.ListSkillInjections(ctx, store.SkillInjectionScopeProject, projectID)
	if err != nil {
		return err
	}
	var userInjections []store.SkillInjection
	userURIs := make(map[string]bool)
	for _, e := range existing {
		if e.ManagedBy != store.ManagedByApp {
			userInjections = append(userInjections, e)
			userURIs[e.SkillURI] = true
		}
	}
	combined := make([]store.SkillInjection, 0, len(planned)+len(userInjections))
	for _, si := range planned {
		uri := rebindSkillInjectionForImport(si.URI, projectID)
		if userURIs[uri] {
			// Preserve user-owned injection with the same URI.
			continue
		}
		combined = append(combined, store.SkillInjection{
			SkillURI:  uri,
			SkillAs:   si.As,
			Optional:  si.Optional,
			SortOrder: si.SortOrder,
			ManagedBy: store.ManagedByApp,
		})
	}
	combined = append(combined, userInjections...)
	return s.store.SetSkillInjections(ctx, store.SkillInjectionScopeProject, projectID, combined, callerID)
}

func (s *Server) upgradeProjectPreStartHook(
	ctx context.Context,
	projectID string,
	planned *projecttransfer.PlannedPreStartHook,
	callerID string,
) error {
	hooks, err := s.store.ListProjectPreStartHooks(ctx, projectID)
	if err != nil {
		return err
	}
	var existingAppHooks []*store.ProjectPreStartHook
	for _, h := range hooks {
		if h.ManagedBy == store.ManagedByApp {
			existingAppHooks = append(existingAppHooks, h)
		}
	}

	if planned == nil {
		for _, h := range existingAppHooks {
			if err := s.store.DeleteProjectPreStartHook(ctx, h.ID, projectID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
		return nil
	}

	name := planned.Entry.Name
	if name == "" {
		name = planned.Entry.Slug
	}
	if len(existingAppHooks) > 0 {
		h := existingAppHooks[0]
		h.Name = name
		h.Description = planned.Entry.Description
		h.Script = planned.Script
		h.UpdatedBy = callerID
		if _, err := s.store.UpdateProjectPreStartHook(ctx, h); err != nil {
			return err
		}
		if h.Status != store.ProjectPreStartHookStatusActive {
			if _, err := s.store.ActivateProjectPreStartHook(ctx, h.ID, projectID); err != nil {
				return err
			}
		}
		return nil
	}

	newHook := &store.ProjectPreStartHook{
		ID:          api.NewUUID(),
		Scope:       store.PreStartHookScopeProject,
		ProjectID:   projectID,
		Name:        name,
		Slug:        planned.Entry.Slug,
		Description: planned.Entry.Description,
		Script:      planned.Script,
		Status:      store.ProjectPreStartHookStatusActive,
		CreatedBy:   callerID,
		UpdatedBy:   callerID,
		ManagedBy:   store.ManagedByApp,
	}
	created, err := s.store.CreateProjectPreStartHook(ctx, newHook)
	if err != nil {
		return err
	}
	hookID := newHook.ID
	if created != nil && created.ID != "" {
		hookID = created.ID
	}
	if _, err := s.store.ActivateProjectPreStartHook(ctx, hookID, projectID); err != nil {
		return fmt.Errorf("activate pre-start hook %q: %w", hookID, err)
	}
	return nil
}

func (s *Server) upgradeProjectEnvVars(
	ctx context.Context,
	projectID string,
	planned []projectbundle.EnvVarEntry,
	merges []projecttransfer.SettingMerge,
	callerID string,
) error {
	plannedByKey := make(map[string]projectbundle.EnvVarEntry, len(planned))
	for _, ev := range planned {
		if !ev.Sensitive {
			plannedByKey[ev.Key] = ev
		}
	}

	for _, m := range merges {
		switch m.Outcome {
		case projecttransfer.MergeOutcomeKeepOverride:
			// User override preserved; do not touch value.
			continue
		case projecttransfer.MergeOutcomeRemove:
			existing, err := s.store.GetEnvVar(ctx, m.Key, store.ScopeProject, projectID)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					continue
				}
				return err
			}
			if existing.ManagedBy == store.ManagedByApp {
				if err := s.store.DeleteEnvVar(ctx, m.Key, store.ScopeProject, projectID); err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
			}
		case projecttransfer.MergeOutcomeFollow:
			evDef := plannedByKey[m.Key]
			injMode := evDef.InjectionMode
			if injMode == "" {
				injMode = store.InjectionModeAsNeeded
			}
			existing, err := s.store.GetEnvVar(ctx, m.Key, store.ScopeProject, projectID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if existing == nil {
				if err := s.store.CreateEnvVar(ctx, &store.EnvVar{
					ID:            api.NewUUID(),
					Key:           m.Key,
					Value:         m.Effective,
					Scope:         store.ScopeProject,
					ScopeID:       projectID,
					Description:   evDef.Description,
					Sensitive:     false,
					InjectionMode: injMode,
					CreatedBy:     callerID,
					ManagedBy:     store.ManagedByApp,
				}); err != nil {
					return err
				}
			} else {
				existing.Value = m.Effective
				if evDef.Description != "" {
					existing.Description = evDef.Description
				}
				existing.InjectionMode = injMode
				if err := s.store.UpdateEnvVar(ctx, existing); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (s *Server) upgradeProjectSettings(
	ctx context.Context,
	project *store.Project,
	merges []projecttransfer.SettingMerge,
) error {
	if len(merges) == 0 {
		return nil
	}
	// Re-fetch project after CAS #1 is held so unrelated concurrent updates
	// (Labels, SharedDirs, non-portable annotations) that committed during the
	// remote fetch are never overwritten by a stale pre-fetch struct.
	fresh, err := s.store.GetProject(ctx, project.ID)
	if err != nil {
		return err
	}
	changed := false
	if fresh.Annotations == nil {
		fresh.Annotations = make(map[string]string)
	}
	for _, sm := range merges {
		if sm.Outcome != projecttransfer.MergeOutcomeFollow {
			continue
		}
		sp, ok := projecttransfer.PortableSettingByAPIKey(sm.Key)
		if !ok {
			continue
		}
		if sm.Effective == "" {
			if _, exists := fresh.Annotations[sp.AnnotationKey]; exists {
				delete(fresh.Annotations, sp.AnnotationKey)
				changed = true
			}
		} else if fresh.Annotations[sp.AnnotationKey] != sm.Effective {
			fresh.Annotations[sp.AnnotationKey] = sm.Effective
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return s.store.UpdateProject(ctx, fresh)
}

func appendBindingHistory(existing []store.AppBindingHistoryEntry, entry store.AppBindingHistoryEntry) []store.AppBindingHistoryEntry {
	out := make([]store.AppBindingHistoryEntry, 0, maxBindingHistoryEntries)
	if entry.Digest != "" {
		out = append(out, entry)
	}
	for _, e := range existing {
		if len(out) >= maxBindingHistoryEntries {
			break
		}
		// Avoid duplicating the immediately preceding digest.
		if len(out) > 0 && out[len(out)-1].Digest == e.Digest {
			continue
		}
		out = append(out, e)
	}
	return out
}

func execChangeFlags(changes []projecttransfer.ExecChange) (hookChanged, binChanged bool) {
	for _, c := range changes {
		switch c.Kind {
		case "pre_start_hook":
			hookChanged = true
		case "bin", "scripts":
			binChanged = true
		}
	}
	return hookChanged, binChanged
}

func storeTemplateFilesToHashes(files []store.TemplateFile) []projecttransfer.RelativeFileHash {
	out := make([]projecttransfer.RelativeFileHash, 0, len(files))
	for _, f := range files {
		out = append(out, projecttransfer.RelativeFileHash{
			Path:   f.Path,
			Mode:   f.Mode,
			SHA256: f.Hash,
		})
	}
	return out
}

func hashStoreTemplateFiles(files []store.TemplateFile) string {
	return projecttransfer.HashRelativeFiles(storeTemplateFilesToHashes(files))
}

// validateAppRef validates a user-supplied git ref (branch, tag, or commit SHA)
// for POST /api/v1/projects/{id}/app/upgrade, rejecting path traversal, query
// or fragment injection, whitespace, control characters, percent-encoding, and
// malformed slash segments while allowing slash-containing branch names such as
// "release/v1".
func validateAppRef(ref string) error {
	if ref == "" {
		return fmt.Errorf("ref must not be empty")
	}
	if strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") {
		return fmt.Errorf("ref must not start or end with '/'")
	}
	if strings.Contains(ref, "..") {
		return fmt.Errorf("ref must not contain '..'")
	}
	for _, r := range ref {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return fmt.Errorf("ref must not contain control characters")
		}
		if unicode.IsSpace(r) {
			return fmt.Errorf("ref must not contain whitespace")
		}
		switch r {
		case '?', '#', '\\', '%', ':', '@':
			return fmt.Errorf("ref contains forbidden character %q", r)
		}
	}
	for _, seg := range strings.Split(ref, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("ref contains invalid path segment %q", seg)
		}
	}
	return nil
}

// withSourceURLRef rewrites rawURL to point at newRef while preserving the
// exact scheme, host, owner, repo, and application subpath. oldRef is used to
// locate the end of a slash-containing ref in /tree/<ref>/<subpath> URLs.
func withSourceURLRef(rawURL, oldRef, newRef string) (string, error) {
	newRef = strings.TrimSpace(newRef)
	orig, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || orig.Scheme == "" || orig.Host == "" {
		return "", fmt.Errorf("invalid bound source URL")
	}
	if orig.User != nil {
		return "", fmt.Errorf("bound source URL must not contain userinfo")
	}
	if newRef == "" {
		return orig.String(), nil
	}
	if err := validateAppRef(newRef); err != nil {
		return "", err
	}

	u := *orig
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	treeIdx := -1
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == "tree" || parts[i] == "blob" {
			treeIdx = i
			break
		}
	}

	var (
		prefixParts  []string
		subpathParts []string
		newRefSegs   = strings.Split(newRef, "/")
	)
	if treeIdx >= 0 {
		prefixParts = append([]string(nil), parts[:treeIdx+1]...)
		afterTree := parts[treeIdx+1:]
		oldSegs := []string(nil)
		if tr := strings.Trim(strings.TrimSpace(oldRef), "/"); tr != "" {
			oldSegs = strings.Split(tr, "/")
		}
		switch {
		case len(oldSegs) > 0 && len(afterTree) >= len(oldSegs) && slices.Equal(afterTree[:len(oldSegs)], oldSegs):
			subpathParts = append([]string(nil), afterTree[len(oldSegs):]...)
		case len(afterTree) > 1:
			subpathParts = append([]string(nil), afterTree[1:]...)
		}

		newParts := make([]string, 0, len(prefixParts)+len(newRefSegs)+len(subpathParts))
		newParts = append(newParts, prefixParts...)
		newParts = append(newParts, newRefSegs...)
		newParts = append(newParts, subpathParts...)
		u.Path = "/" + strings.Join(newParts, "/")
		q := u.Query()
		q.Del("ref")
		u.RawQuery = q.Encode()
	} else {
		q := u.Query()
		q.Set("ref", newRef)
		u.RawQuery = q.Encode()
	}

	rewritten := u.String()
	parsed, err := url.Parse(rewritten)
	if err != nil {
		return "", fmt.Errorf("failed to re-parse rewritten source URL: %w", err)
	}
	if parsed.Scheme != orig.Scheme || parsed.Host != orig.Host || parsed.User != nil || parsed.Fragment != orig.Fragment {
		return "", fmt.Errorf("rewritten source URL altered scheme, host, userinfo, or fragment")
	}
	if treeIdx >= 0 {
		parsedParts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
		wantLen := len(prefixParts) + len(newRefSegs) + len(subpathParts)
		if len(parsedParts) != wantLen ||
			!slices.Equal(parsedParts[:len(prefixParts)], prefixParts) ||
			!slices.Equal(parsedParts[len(prefixParts):len(prefixParts)+len(newRefSegs)], newRefSegs) ||
			!slices.Equal(parsedParts[len(prefixParts)+len(newRefSegs):], subpathParts) {
			return "", fmt.Errorf("rewritten source URL altered repository or application subpath")
		}
	}
	return rewritten, nil
}
