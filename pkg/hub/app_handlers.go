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
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/appsnapshot"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/appbinding"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projecttransfer"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	"github.com/Masterminds/semver/v3"
)

const (
	// ErrCodeAppManaged is returned (409) when a user attempts to mutate a
	// resource row owned by a bound Scion Application.
	ErrCodeAppManaged = "app_managed"

	// ErrCodeAppSourceUnpinnable is returned (422) when application.bind is
	// requested on a remote source that does not yield a pinned commit SHA.
	ErrCodeAppSourceUnpinnable = "app_source_unpinnable"

	// ErrCodeAppMountNameConflict is returned (409) when an application's
	// mountName collides with a project shared directory name.
	ErrCodeAppMountNameConflict = "app_mount_name_conflict"

	// ErrCodeAppBrokerUnsupported is returned (412) when dispatching an agent
	// in an app-bound project to a broker lacking BrokerCapabilities.AppSnapshots.
	ErrCodeAppBrokerUnsupported = "app_broker_unsupported"

	// ErrCodeAppApplyIncomplete is returned (409) when an agent create/start is
	// attempted while a project's app binding apply_state != ok.
	ErrCodeAppApplyIncomplete = "app_apply_incomplete"

	// ErrCodeAppLocalSourceRefused is returned (403) when a source_kind=local
	// application install, upgrade, attach, or sync is attempted on a hosted Hub
	// (design-app.md §4.10 A6, AC-7).
	ErrCodeAppLocalSourceRefused = "app_local_source_refused"

	// ErrCodeAppAlreadyBound is returned (409) when attaching an application to
	// a project that already has an active project_app_bindings row.
	ErrCodeAppAlreadyBound = "app_already_bound"
)

// ProjectAppAttachRequest is the JSON request body for
// POST /api/v1/projects/{id}/app/attach.
type ProjectAppAttachRequest struct {
	SourceURL                    string            `json:"sourceUrl"`
	SourceKind                   string            `json:"sourceKind,omitempty"`
	Ref                          string            `json:"ref,omitempty"`
	SubPath                      string            `json:"subPath,omitempty"`
	DryRun                       bool              `json:"dryRun,omitempty"`
	ExpectedDigest               string            `json:"expectedDigest,omitempty"`
	ExpectedSourceCommit         string            `json:"expectedSourceCommit,omitempty"`
	AcknowledgeExecutableContent bool              `json:"acknowledgeExecutableContent,omitempty"`
	Resolutions                  map[string]string `json:"resolutions,omitempty"`
}

// appInstallOptions carries application-binding inputs from handleProjectImport
// into executeProjectImport when req.Application.Bind is true or when importing
// a v1alpha2 reference-exported bundle (manifest.Application.Source != nil).
type appInstallOptions struct {
	ManagedBy                  string
	SourceKind                 string
	Snapshot                   *appsnapshot.BuildResult
	SourceURL                  string // sanitized
	SourceRef                  string
	SourceCommit               string
	MountName                  string
	PathOnPATH                 bool
	ResolvedTemplates          []appsnapshot.ResolvedTemplate
	ReferenceBundle            *projectbundle.Bundle
	ReferencePlan              *projecttransfer.ImportPlan
	ReferenceResolvedTemplates []appsnapshot.ResolvedTemplate
}

// applicationsEnabled reports whether Scion Applications are enabled on this
// Hub. Per design §0, project.applications also requires project.template_bundles.
func (s *Server) applicationsEnabled() bool {
	return s.experimentEnabled(experiments.ProjectApplications) &&
		s.experimentEnabled(experiments.ProjectTemplateBundles)
}

func (s *Server) appBindingService() *appbinding.Service {
	svc := appbinding.NewService(s.store, s.GetStorage(), s.HubID())
	if hostBase, subPathRoot, ok := s.appSnapshotSharedRoot(); ok {
		svc.WithSharedRoot(hostBase, subPathRoot)
	}
	return svc
}

// appSnapshotSharedRoot returns the Hub's M2 shared-backend mount root and
// subPathRoot when server.project_storage (or the shared-dir layout) is a
// shared backend (nfs, gke-shared-volume, cloudrun-volume).
func (s *Server) appSnapshotSharedRoot() (hostBase, subPathRoot string, ok bool) {
	layout, _, err := s.sharedDirLayout()
	if err != nil || !layout.Backend.Shared() || layout.HostBase == "" {
		return "", "", false
	}
	return layout.HostBase, layout.SubPathRoot, true
}

// refuseAppManaged writes a 409 app_managed error and returns true when
// managedBy indicates the target row is owned by a bound Scion Application.
func refuseAppManaged(w http.ResponseWriter, managedBy string) bool {
	if managedBy != store.ManagedByApp {
		return false
	}
	writeError(w, http.StatusConflict, ErrCodeAppManaged,
		"Resource is managed by a bound application; detach the application to edit", nil)
	return true
}

// ProjectAppResponse is the JSON payload returned by GET /api/v1/projects/{id}/app.
type ProjectAppResponse struct {
	Binding  *store.ProjectAppBinding `json:"binding"`
	Snapshot *store.AppSnapshot       `json:"snapshot,omitempty"`
	Latest   *appbinding.LatestInfo   `json:"latest,omitempty"`
}

// handleProjectApp serves /api/v1/projects/{id}/app and its sub-actions
// (upgrade, rollback, detach). Requires project.applications &&
// project.template_bundles and refuses non-user identities with 403.
func (s *Server) handleProjectApp(w http.ResponseWriter, r *http.Request, projectID, subPath string) {
	if !s.applicationsEnabled() {
		NotFound(w, "route")
		return
	}
	switch subPath {
	case "":
		// handled below (GET)
	case "attach":
		handleProjectAppAttach(s, w, r, projectID)
		return
	case "upgrade":
		s.handleProjectAppUpgrade(w, r, projectID)
		return
	case "rollback":
		s.handleProjectAppRollback(w, r, projectID)
		return
	case "detach":
		s.handleProjectAppDetach(w, r, projectID)
		return
	case "sync":
		s.handleProjectAppSync(w, r, projectID)
		return
	default:
		NotFound(w, "route")
		return
	}
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return
	}
	if _, ok := identity.(UserIdentity); !ok {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Project application endpoints require a user identity", nil)
		return
	}

	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if !s.authorize(w, r, projectResource(project), ActionRead) {
		return
	}

	binding, err := s.appBindingService().GetBinding(ctx, project.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusOK, ProjectAppResponse{Binding: nil})
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	resp := ProjectAppResponse{Binding: binding}
	if snap, snapErr := s.store.GetAppSnapshot(ctx, binding.Digest); snapErr == nil {
		resp.Snapshot = snap
	}
	resolver := s.appDriftResolver
	if resolver == nil {
		resolver = func(driftCtx context.Context, sourceURL, _ string) (scmfetch.Fetcher, scmfetch.Source, scmfetch.Credential, error) {
			if !s.workstation {
				if _, err := s.checkImportSource(sourceURL); err != nil {
					return nil, scmfetch.Source{}, scmfetch.Credential{}, err
				}
			}
			reg := s.getImportSCMRegistry(s.templateDriftLimits())
			fetcher, src, err := reg.ForURL(sourceURL)
			if err != nil {
				return nil, scmfetch.Source{}, scmfetch.Credential{}, err
			}
			cred := s.scmCredential(driftCtx, scmCredRequest{
				Repo:    src.Repo,
				Scope:   store.TemplateScopeProject,
				ScopeID: project.ID,
				Quiet:   true,
			})
			return fetcher, src, cred, nil
		}
	}
	resp.Latest = s.appDrift.Check(ctx, binding, resolver)
	writeJSON(w, http.StatusOK, resp)
}

// handleAppSnapshots serves GET /api/v1/apps/snapshots/{digest} for Runtime
// Brokers hydrating an immutable application snapshot.
func (s *Server) handleAppSnapshots(w http.ResponseWriter, r *http.Request) {
	if !s.applicationsEnabled() {
		NotFound(w, "route")
		return
	}
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}
	const prefix = "/api/v1/apps/snapshots/"
	digest := strings.TrimPrefix(r.URL.Path, prefix)
	if strings.Contains(digest, "/") {
		// No such route: the digest is the only segment.
		NotFound(w, "route")
		return
	}
	brokerIdent := GetBrokerIdentityFromContext(r.Context())
	if brokerIdent == nil {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Application snapshot endpoints require a runtime broker identity", nil)
		return
	}
	if digest == "" {
		BadRequest(w, "invalid snapshot digest path")
		return
	}
	if err := appsnapshot.ValidateDigest(digest); err != nil {
		BadRequest(w, err.Error())
		return
	}

	// Broker scoping: a broker may fetch a snapshot only if it provides for a
	// project whose binding (current or history) references digest, or hosts a
	// non-deleted agent whose AppliedConfig.AppDigest equals digest.
	if !s.brokerMayReadAppSnapshot(r.Context(), brokerIdent.BrokerID(), digest) {
		NotFound(w, "app snapshot")
		return
	}

	// Local-storage blob proxy: GET /api/v1/apps/snapshots/{digest}?blob=<sha256>
	if blobSHA := strings.TrimSpace(r.URL.Query().Get("blob")); blobSHA != "" {
		s.serveAppSnapshotBlob(w, r, digest, blobSHA)
		return
	}

	page := 1
	if p := strings.TrimSpace(r.URL.Query().Get("page")); p != "" {
		parsed, err := strconv.Atoi(p)
		if err != nil || parsed < 1 {
			BadRequest(w, "invalid page query parameter")
			return
		}
		page = parsed
	}
	pageSize := appbinding.DefaultBlobPageSize
	if ps := strings.TrimSpace(r.URL.Query().Get("pageSize")); ps != "" {
		parsed, err := strconv.Atoi(ps)
		if err != nil || parsed < 1 {
			BadRequest(w, "invalid pageSize query parameter")
			return
		}
		pageSize = parsed
	}

	resp, err := s.appBindingService().GetSnapshotManifest(r.Context(), digest, page, pageSize)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "app snapshot")
			return
		}
		if errors.Is(err, store.ErrInvalidInput) {
			BadRequest(w, err.Error())
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	// For local storage, rewrite file:// URLs to authenticated HTTP proxy URLs
	// so remote brokers can hydrate snapshots over HTTP (matching template downloads).
	if stor := s.GetStorage(); stor != nil && stor.Provider() == storage.ProviderLocal {
		hubBase := strings.TrimSuffix(s.proxyBaseURL(r), "/")
		if hubBase != "" {
			escapedDigest := url.PathEscape(digest)
			for i := range resp.Blobs {
				if resp.Blobs[i].URL == "" || strings.HasPrefix(resp.Blobs[i].URL, "file://") {
					resp.Blobs[i].URL = hubBase + "/api/v1/apps/snapshots/" + escapedDigest + "?blob=" + url.QueryEscape(resp.Blobs[i].SHA256)
				}
			}
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

// brokerMayReadAppSnapshot reports whether brokerID is authorized to hydrate
// snapshot digest (design §4.5: broker scoping on /apps/snapshots/{digest}).
func (s *Server) brokerMayReadAppSnapshot(ctx context.Context, brokerID, digest string) bool {
	if brokerID == "" || digest == "" {
		return false
	}
	providers, err := s.store.GetBrokerProjects(ctx, brokerID)
	if err == nil {
		for _, p := range providers {
			binding, bErr := s.store.GetProjectAppBinding(ctx, p.ProjectID)
			if bErr != nil || binding == nil {
				continue
			}
			if binding.Digest == digest {
				return true
			}
			for _, h := range binding.History {
				if h.Digest == digest {
					return true
				}
			}
		}
	}
	// Also allow if any non-deleted agent assigned to this broker is pinned to digest.
	cursor := ""
	for {
		res, aErr := s.store.ListAgents(ctx, store.AgentFilter{
			RuntimeBrokerID: brokerID,
		}, store.ListOptions{
			Limit:  500,
			Cursor: cursor,
		})
		if aErr != nil || res == nil {
			break
		}
		for _, a := range res.Items {
			if a.AppliedConfig != nil && a.AppliedConfig.AppDigest == digest {
				return true
			}
		}
		if res.NextCursor == "" || len(res.Items) == 0 {
			break
		}
		cursor = res.NextCursor
	}
	return false
}

// serveAppSnapshotBlob streams a single verified blob belonging to digest for
// local-storage Hubs serving remote brokers over HTTP.
func (s *Server) serveAppSnapshotBlob(w http.ResponseWriter, r *http.Request, digest, blobSHA string) {
	if !appsnapshot.IsValidSHA256Hex(blobSHA) {
		BadRequest(w, "invalid blob sha256")
		return
	}
	stor := s.GetStorage()
	if stor == nil {
		RuntimeError(w, "Storage not configured")
		return
	}
	ctx := r.Context()
	if _, err := s.store.GetAppSnapshot(ctx, digest); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "app snapshot")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	manifest, err := appsnapshot.LoadManifest(ctx, stor, s.HubID(), digest)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			NotFound(w, "app snapshot")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	found := false
	for _, e := range manifest.Entries {
		if e.SHA256 == blobSHA {
			found = true
			break
		}
	}
	if !found {
		NotFound(w, "app snapshot blob")
		return
	}

	rc, _, err := stor.Download(ctx, appsnapshot.BlobStoragePath(s.HubID(), blobSHA))
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			NotFound(w, "app snapshot blob")
			return
		}
		RuntimeError(w, "Failed to download app snapshot blob")
		return
	}
	defer func() { _ = rc.Close() }()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

// startAppSnapshotGC runs the hourly application snapshot garbage collector
// until ctx ends (design §4.7, following startTemplateBlobGC).
func (s *Server) startAppSnapshotGC(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(appbinding.SnapshotGCInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !s.applicationsEnabled() {
					continue
				}
				stor := s.GetStorage()
				if stor == nil {
					continue
				}
				sharedRoot, subPathRoot, _ := s.appSnapshotSharedRoot()
				report, err := appbinding.CollectGarbage(
					ctx,
					s.store,
					stor,
					s.HubID(),
					sharedRoot,
					subPathRoot,
					appbinding.DefaultSnapshotGCGrace,
					time.Now().UTC(),
				)
				if err != nil {
					slog.WarnContext(ctx, "app snapshot gc pass failed", "error", err)
					continue
				}
				if report.DeletedSnapshots > 0 || report.DeletedBlobs > 0 || report.DeletedSharedTrees > 0 || report.Errors > 0 {
					slog.InfoContext(ctx, "app snapshot gc pass completed",
						"scanned", report.ScannedSnapshots,
						"rooted", report.RootedSnapshots,
						"kept_young", report.KeptYoung,
						"deleted_snapshots", report.DeletedSnapshots,
						"deleted_manifests", report.DeletedManifests,
						"deleted_blobs", report.DeletedBlobs,
						"deleted_shared_trees", report.DeletedSharedTrees,
						"errors", report.Errors,
					)
				}
			}
		}
	}()
}

// handleProjectAppAttach serves POST /api/v1/projects/{id}/app/attach.
// Implemented as a package-level function to respect pkg/hub top-level
// (*Server) method budgets while reusing shared upgrade planning & validation.
func handleProjectAppAttach(s *Server, w http.ResponseWriter, r *http.Request, projectID string) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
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
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Project application endpoints require a user identity", nil)
		return
	}

	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if !s.authorize(w, r, projectResource(project), ActionUpdate) {
		return
	}

	var req ProjectAppAttachRequest
	if !decodeStrictJSONBody(w, r, false, &req) {
		return
	}

	if existingBinding, bErr := s.appBindingService().GetBinding(ctx, project.ID); bErr == nil && existingBinding != nil {
		writeError(w, http.StatusConflict, ErrCodeAppAlreadyBound,
			"Project is already bound to a Scion Application; detach first to attach a different source", nil)
		return
	} else if bErr != nil && !errors.Is(bErr, store.ErrNotFound) {
		writeErrorFromErr(w, bErr, "")
		return
	}

	resolved, resErr := appbinding.ResolveAttachSource(req.SourceURL, req.SourceKind, req.Ref, req.SubPath)
	if resErr != nil {
		var ve *appbinding.AttachValidationError
		if errors.As(resErr, &ve) {
			ValidationError(w, ve.Message, map[string]interface{}{"field": ve.Field})
			return
		}
		ValidationError(w, resErr.Error(), nil)
		return
	}

	var (
		newBundle         *projectbundle.Bundle
		newIdx            projectbundle.Index
		resolvedTemplates []appsnapshot.ResolvedTemplate
		sourceCommit      string
		storedURL         string
		effectiveRef      string
	)

	if resolved.Kind == store.AppSourceKindLocal {
		if !s.workstation {
			writeError(w, http.StatusForbidden, ErrCodeAppLocalSourceRefused,
				"Local application sources (source_kind=local) are only supported on workstation Hubs", nil)
			return
		}
		localDir, localErr := appbinding.ResolveLocalSourceDir(resolved.EffectiveURL)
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
		defer func() { _ = b.Close() }()
		staged, stageErr := resolveURITemplatesForApp(s, ctx, localDir, b, idx, projectURITemplateCredFor(s, project.ID))
		if stageErr != nil {
			writeURITemplateStageError(s, w, stageErr)
			return
		}
		defer staged.Cleanup()
		newBundle = staged.Bundle
		newIdx = staged.Index
		resolvedTemplates = staged.ResolvedTemplates
		storedURL = localDir
	} else {
		if s.workstation {
			if !config.IsRemoteURI(resolved.EffectiveURL) {
				BadRequest(w, "sourceUrl must be a remote URI (http://, https://, or rclone)")
				return
			}
		} else if s.refuseImportSource(w, resolved.EffectiveURL) {
			return
		}

		fetched, fetchErr := s.fetchRemoteForImportWithResult(ctx, store.TemplateScopeProject, project.ID, resolved.EffectiveURL)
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
				"Application source did not resolve to a pinned commit SHA", nil)
			return
		}

		b, idx, readErr := projectbundle.ReadSourceDir(fetched.Path, projectbundle.DefaultSourceLimits())
		if readErr != nil {
			if writeBundleError(w, readErr) {
				return
			}
			BadRequest(w, "Failed to read application source from remote repository")
			return
		}
		defer func() { _ = b.Close() }()
		staged, stageErr := resolveURITemplatesForApp(s, ctx, fetched.Path, b, idx, projectURITemplateCredFor(s, project.ID))
		if stageErr != nil {
			writeURITemplateStageError(s, w, stageErr)
			return
		}
		defer staged.Cleanup()
		newBundle = staged.Bundle
		newIdx = staged.Index
		resolvedTemplates = staged.ResolvedTemplates
		sourceCommit = fetched.Commit
		storedURL = resolved.StoredURL
		effectiveRef = resolved.Ref
		if effectiveRef == "" {
			effectiveRef = fetched.Ref
		}
		if effectiveRef == "" {
			effectiveRef = appbinding.ExtractSourceRef(storedURL)
		}
	}

	if newBundle.Manifest.Application == nil {
		writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError,
			"Target source does not declare a v1alpha2 application section", nil)
		return
	}

	newSnap, snapErr := s.appBindingService().PlanSnapshotWithResolvedTemplates(newBundle, newIdx, resolvedTemplates)
	if snapErr != nil {
		slog.Error("app attach: failed to plan target snapshot", "project_id", project.ID, "error", snapErr)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to build target snapshot", nil)
		return
	}

	toRef := projecttransfer.SnapshotRef{
		Digest:  newSnap.Digest,
		Commit:  sourceCommit,
		Version: newBundle.Manifest.Metadata.Version,
	}
	facts, err := s.buildUpgradeFacts(ctx, project, projecttransfer.SnapshotRef{}, toRef, req.Resolutions, newSnap.BinaryPaths)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	plan, err := projecttransfer.PlanUpgrade(nil, projectbundle.Index{}, newBundle, newIdx, facts)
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
			SourceCommit:      sourceCommit,
			ResolvedTemplates: resolvedTemplates,
			Plan:              plan,
		})
		return
	}

	// Non-dry-run pinning checks (TOCTOU protection).
	if strings.TrimSpace(req.ExpectedDigest) == "" {
		writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError,
			"expectedDigest is required for non-dryRun attach", map[string]interface{}{"field": "expectedDigest"})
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
	if resolved.Kind == store.AppSourceKindSCM {
		if strings.TrimSpace(req.ExpectedSourceCommit) == "" {
			writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError,
				"expectedSourceCommit is required for non-dryRun SCM attach", map[string]interface{}{"field": "expectedSourceCommit"})
			return
		}
		if req.ExpectedSourceCommit != sourceCommit {
			writeError(w, http.StatusConflict, projectbundle.ErrCodeIntegrityMismatch,
				"Target source commit moved between preview and apply",
				map[string]interface{}{
					"expectedSourceCommit": escapeBundleControlChars(req.ExpectedSourceCommit),
					"actualSourceCommit":   sourceCommit,
				})
			return
		}
	} else if strings.TrimSpace(req.ExpectedSourceCommit) != "" {
		// Local source has empty commit; reject caller-supplied commit pin.
		writeError(w, http.StatusConflict, projectbundle.ErrCodeIntegrityMismatch,
			"expectedSourceCommit does not match local application source",
			map[string]interface{}{
				"expectedSourceCommit": escapeBundleControlChars(req.ExpectedSourceCommit),
				"actualSourceCommit":   "",
			})
		return
	}

	if !s.validateUpgradeApplyPreconditions(w, ctx, project, plan, req.AcknowledgeExecutableContent) {
		return
	}

	// Phase 1: Persist snapshot & insert applying binding row before mutating project resources.
	if err := s.appBindingService().PersistSnapshot(ctx, newBundle, newSnap, storedURL, sourceCommit); err != nil {
		slog.Error("app attach: failed to store target snapshot", "project_id", project.ID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to store target application snapshot", nil)
		return
	}

	applyingBinding := &store.ProjectAppBinding{
		ProjectID:      project.ID,
		SourceKind:     resolved.Kind,
		SourceURL:      storedURL,
		Ref:            effectiveRef,
		Commit:         sourceCommit,
		Digest:         newSnap.Digest,
		Name:           newBundle.Manifest.Metadata.Name,
		Version:        newBundle.Manifest.Metadata.Version,
		MountName:      newBundle.Manifest.Application.EffectiveMountName(newBundle.Manifest.Metadata.Name),
		PathOnPATH:     newBundle.Manifest.Application.PathEnabled(),
		DefaultsDigest: projecttransfer.ComputeDefaultsDigest(newBundle.Manifest),
		ApplyState:     store.AppApplyStateApplying,
		Revision:       1,
		UpdatedBy:      userIdent.ID(),
	}
	inserted, bindErr := s.appBindingService().BindProject(ctx, applyingBinding)
	if bindErr != nil {
		if errors.Is(bindErr, store.ErrAlreadyExists) {
			writeError(w, http.StatusConflict, ErrCodeAppAlreadyBound,
				"Project is already bound to a Scion Application", nil)
			return
		}
		writeErrorFromErr(w, bindErr, "")
		return
	}

	// Phase 2: Apply resources with non-destructive-first ordering & LIFO cleanup.
	partialMutation, applyErr := applyAttachSnapshotToProject(s, ctx, project, newBundle, plan, resolvedTemplates, userIdent.ID())
	if applyErr != nil {
		slog.ErrorContext(ctx, "app attach: apply failed",
			"project_id", project.ID,
			"partial_mutation", partialMutation,
			"error", applyErr,
		)
		compCtx := context.WithoutCancel(ctx)
		if !partialMutation {
			if detachErr := s.store.DetachProjectApp(compCtx, project.ID, inserted.Revision); detachErr == nil {
				if errors.Is(applyErr, errAttachConflict) {
					writeError(w, http.StatusConflict, errCodeImportConflicts,
						"A conflicting project resource was created concurrently; refresh preview and resolve conflicts",
						map[string]interface{}{"partialMutation": false})
					return
				}
				writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
					"Application attach failed and was rolled back",
					map[string]interface{}{"partialMutation": false})
				return
			}
			partialMutation = true
		}
		failedBinding := *inserted
		failedBinding.ApplyState = store.AppApplyStateFailed
		failedBinding.UpdatedBy = userIdent.ID()
		if _, setErr := s.store.UpdateProjectAppBindingCAS(compCtx, &failedBinding, inserted.Revision); setErr != nil {
			slog.ErrorContext(ctx, "app attach: failed to mark binding apply_state=failed",
				"project_id", project.ID, "error", setErr)
		}
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Application attach failed after partial mutation (apply_state=failed; retry or detach)",
			map[string]interface{}{
				"applyState":      store.AppApplyStateFailed,
				"partialMutation": partialMutation,
			})
		return
	}

	// Phase 3: CAS apply_state: "applying" -> "ok" and emit audit event.
	okBinding := *inserted
	okBinding.ApplyState = store.AppApplyStateOK
	okBinding.UpdatedBy = userIdent.ID()
	finalBinding, commitErr := s.store.UpdateProjectAppBindingCAS(context.WithoutCancel(ctx), &okBinding, inserted.Revision)
	if commitErr != nil {
		if errors.Is(commitErr, store.ErrRevisionConflict) {
			writeError(w, http.StatusConflict, ErrCodeRevisionConflict,
				"Application binding was modified concurrently during attach.", nil)
			return
		}
		writeErrorFromErr(w, commitErr, "")
		return
	}

	auditSourceURL := sanitizeBundleSourceProvenance(storedURL, sourceCommit)
	if resolved.Kind == store.AppSourceKindLocal {
		auditSourceURL = "local:" + escapeBundleControlChars(storedURL)
	}
	hookChanged, binChanged := execChangeFlags(plan.ExecutableChanges)
	slog.InfoContext(ctx, "audit: project.app.attach",
		"event", "project.app.attach",
		"project_id", project.ID,
		"actor_id", userIdent.ID(),
		"app_name", finalBinding.Name,
		"app_version", finalBinding.Version,
		"source_kind", finalBinding.SourceKind,
		"source_url", auditSourceURL,
		"to_commit", finalBinding.Commit,
		"to_digest", finalBinding.Digest,
		"hook_changed", hookChanged,
		"bin_changed", binChanged,
	)

	writeJSON(w, http.StatusOK, ProjectAppUpgradeResponse{
		DryRun:            false,
		SnapshotDigest:    finalBinding.Digest,
		SourceCommit:      finalBinding.Commit,
		ResolvedTemplates: resolvedTemplates,
		Plan:              plan,
		Binding:           finalBinding,
	})
}

var errAttachConflict = errors.New("concurrent resource conflict during attach")

// applyAttachSnapshotToProject applies an attach UpgradePlan to an unbound
// project in non-destructive-first order:
//  1. Create newly added/renamed rows (LIFO-rollbackable if an error occurs).
//  2. Perform in-place replace overwrites, pre-start hook activation,
//     skill-injection updates, and project settings updates (sets
//     partialMutation = true before any non-rollbackable write executes).
//  3. Record provenance for adopted/replaced rows in one transaction via
//     SetProjectAppResourceProvenance.
func applyAttachSnapshotToProject(
	s *Server,
	ctx context.Context,
	project *store.Project,
	bundle *projectbundle.Bundle,
	plan *projecttransfer.UpgradePlan,
	resolvedTemplates []appsnapshot.ResolvedTemplate,
	callerID string,
) (partialMutation bool, retErr error) {
	ip := plan.ImportPlan
	if ip == nil {
		return false, fmt.Errorf("attach plan has no target import plan")
	}
	resolvedBySlug := resolvedTemplateBySlug(resolvedTemplates)

	var rollbacks []func(context.Context)
	defer func() {
		if retErr != nil && !partialMutation {
			cleanCtx := context.WithoutCancel(ctx)
			for i := len(rollbacks) - 1; i >= 0; i-- {
				rollbacks[i](cleanCtx)
			}
		}
	}()

	var provenance []store.AppResourceProvenance

	// Pre-index existing user rows so we can separate non-destructive creates from
	// destructive in-place replaces.
	existingHCRes, err := s.store.ListHarnessConfigs(ctx, store.HarnessConfigFilter{
		Scope: store.HarnessConfigScopeProject, ScopeID: project.ID,
	}, store.ListOptions{Limit: 1000})
	if err != nil {
		return false, fmt.Errorf("list harness configs: %w", err)
	}
	hcBySlug := make(map[string]*store.HarnessConfig, len(existingHCRes.Items))
	for i := range existingHCRes.Items {
		hc := existingHCRes.Items[i]
		hcBySlug[hc.Slug] = &hc
	}

	existingTmplRes, err := s.store.ListTemplates(ctx, store.TemplateFilter{
		Scope: store.TemplateScopeProject, ScopeID: project.ID,
	}, store.ListOptions{Limit: 1000})
	if err != nil {
		return false, fmt.Errorf("list templates: %w", err)
	}
	tmplBySlug := make(map[string]*store.Template, len(existingTmplRes.Items))
	for i := range existingTmplRes.Items {
		t := existingTmplRes.Items[i]
		tmplBySlug[t.Slug] = &t
	}

	existingSkillRes, err := s.store.ListSkills(ctx, store.SkillFilter{
		Scope: store.SkillScopeProject, ScopeID: project.ID,
	}, store.ListOptions{Limit: 1000})
	if err != nil {
		return false, fmt.Errorf("list skills: %w", err)
	}
	skillBySlug := make(map[string]*store.Skill, len(existingSkillRes.Items))
	for i := range existingSkillRes.Items {
		sk := existingSkillRes.Items[i]
		skillBySlug[sk.Slug] = &sk
	}

	existingHooks, err := s.store.ListProjectPreStartHooks(ctx, project.ID)
	if err != nil {
		return false, fmt.Errorf("list pre-start hooks: %w", err)
	}
	hookBySlug := make(map[string]*store.ProjectPreStartHook, len(existingHooks))
	for _, h := range existingHooks {
		hookBySlug[h.Slug] = h
	}

	stor := s.GetStorage()

	// ── Pass A: Non-destructive creates (new/renamed rows) ───────────────
	var replaceHCs []projecttransfer.PlannedHarnessConfig
	for _, phc := range ip.HarnessConfigs {
		if existing, ok := hcBySlug[phc.Entry.Slug]; ok {
			switch phc.Resolution {
			case "adopt":
				provenance = append(provenance, store.AppResourceProvenance{
					Kind: "harness-config", ID: existing.ID, AppSlug: phc.OriginalSlug,
				})
			case "replace":
				replaceHCs = append(replaceHCs, phc)
			default:
				return false, fmt.Errorf("%w: harness-config %q already exists without adopt or replace resolution", errAttachConflict, phc.Entry.Slug)
			}
			continue
		}
		if stor == nil {
			return false, errHarnessConfigStorageNotConfigured
		}
		name := phc.Entry.Name
		if name == "" {
			name = phc.Entry.Slug
		}
		target := &store.HarnessConfig{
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
			AppSlug:     phc.OriginalSlug,
		}
		storagePath := s.harnessConfigBlobStoragePath(target)
		target.StoragePath = storagePath
		target.StorageBucket = stor.Bucket()
		target.StorageURI = storage.StorageURIForPath(storageProviderOf(stor), stor.Bucket(), storagePath)
		if err := uploadAndCommitHarnessConfig(s, ctx, stor, bundle, target, phc, true); err != nil {
			return false, fmt.Errorf("harness config %q: %w", phc.Entry.Slug, err)
		}
		createdID := target.ID
		rollbacks = append(rollbacks, func(c context.Context) {
			_ = s.store.DeleteHarnessConfig(c, createdID)
		})
	}

	var replaceTmpls []projecttransfer.PlannedTemplate
	for _, pt := range ip.Templates {
		origSlug := pt.OriginalSlug
		if origSlug == "" {
			origSlug = pt.Entry.Slug
		}
		rt, hasResolved := resolvedBySlug[origSlug]
		if existing, ok := tmplBySlug[pt.Entry.Slug]; ok {
			switch pt.Resolution {
			case "adopt":
				prov := store.AppResourceProvenance{
					Kind: "template", ID: existing.ID, AppSlug: pt.OriginalSlug,
				}
				if hasResolved {
					prov.SourceURL = rt.URI
					prov.SourceCommit = rt.Commit
				}
				provenance = append(provenance, prov)
			case "replace":
				replaceTmpls = append(replaceTmpls, pt)
			default:
				return false, fmt.Errorf("%w: template %q already exists without adopt or replace resolution", errAttachConflict, pt.Entry.Slug)
			}
			continue
		}
		if stor == nil {
			return false, errTemplateStorageNotConfigured
		}
		name := pt.Entry.Name
		if name == "" {
			name = pt.Entry.Slug
		}
		target := &store.Template{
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
			AppSlug:     pt.OriginalSlug,
		}
		sourceCommit := ""
		if hasResolved {
			target.SourceURL = rt.URI
			sourceCommit = rt.Commit
		}
		storagePath := s.templateBlobStoragePath(target)
		target.StoragePath = storagePath
		target.StorageBucket = stor.Bucket()
		target.StorageURI = storage.StorageURIForPath(storageProviderOf(stor), stor.Bucket(), storagePath)
		if err := uploadAndCommitTemplate(s, ctx, stor, bundle, target, pt, true, sourceCommit); err != nil {
			return false, fmt.Errorf("template %q: %w", pt.Entry.Slug, err)
		}
		createdID := target.ID
		rollbacks = append(rollbacks, func(c context.Context) {
			_ = s.store.DeleteTemplate(c, createdID)
		})
	}

	var replaceSkills []projecttransfer.PlannedSkill
	for _, ps := range ip.Skills {
		if existing, ok := skillBySlug[ps.Entry.Slug]; ok {
			switch ps.Resolution {
			case "adopt":
				provenance = append(provenance, store.AppResourceProvenance{
					Kind: "skill", ID: existing.ID, AppSlug: ps.OriginalSlug,
				})
			case "replace":
				replaceSkills = append(replaceSkills, ps)
			default:
				return false, fmt.Errorf("%w: skill %q already exists without adopt or replace resolution", errAttachConflict, ps.Entry.Slug)
			}
			continue
		}
		if stor == nil {
			return false, errors.New("storage not configured")
		}
		name := ps.Entry.Name
		if name == "" {
			name = ps.Entry.Slug
		}
		storagePath := storage.SkillStoragePath(s.HubID(), store.SkillScopeProject, project.ID, ps.Entry.Slug)
		skill := &store.Skill{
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
			AppSlug:       ps.OriginalSlug,
		}
		if err := s.store.CreateSkill(ctx, skill); err != nil {
			return false, fmt.Errorf("create skill %q: %w", ps.Entry.Slug, err)
		}
		createdID := skill.ID
		rollbacks = append(rollbacks, func(c context.Context) {
			_ = s.store.PurgeSkill(c, createdID)
		})
		if err := syncSkillVersionsForAttach(s, ctx, stor, bundle, skill, ps, callerID); err != nil {
			return false, err
		}
	}

	// Non-sensitive env vars: create new ones first; queue existing ones for Pass B / provenance.
	plannedEnvByKey := make(map[string]projectbundle.EnvVarEntry, len(ip.EnvVars))
	for _, ev := range ip.EnvVars {
		if !ev.Sensitive {
			plannedEnvByKey[ev.Key] = ev
		}
	}
	var replaceEnvMerges []projecttransfer.SettingMerge
	for _, m := range plan.EnvValues {
		if m.Outcome != projecttransfer.MergeOutcomeFollow {
			continue
		}
		existing, err := s.store.GetEnvVar(ctx, m.Key, store.ScopeProject, project.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return false, fmt.Errorf("get env var %q: %w", m.Key, err)
		}
		if existing == nil {
			evDef := plannedEnvByKey[m.Key]
			injMode := evDef.InjectionMode
			if injMode == "" {
				injMode = store.InjectionModeAsNeeded
			}
			if err := s.store.CreateEnvVar(ctx, &store.EnvVar{
				ID:            api.NewUUID(),
				Key:           m.Key,
				Value:         m.Effective,
				Scope:         store.ScopeProject,
				ScopeID:       project.ID,
				Description:   evDef.Description,
				Sensitive:     false,
				InjectionMode: injMode,
				CreatedBy:     callerID,
				ManagedBy:     store.ManagedByApp,
			}); err != nil {
				return false, fmt.Errorf("create env var %q: %w", m.Key, err)
			}
			key := m.Key
			rollbacks = append(rollbacks, func(c context.Context) {
				_ = s.store.DeleteEnvVar(c, key, store.ScopeProject, project.ID)
			})
		} else if m.Resolution == "adopt" {
			provenance = append(provenance, store.AppResourceProvenance{
				Kind: "env-var", Key: m.Key,
			})
		} else if m.Resolution == "replace" {
			replaceEnvMerges = append(replaceEnvMerges, m)
		} else {
			return false, fmt.Errorf("%w: env-var %q already exists without adopt or replace resolution", errAttachConflict, m.Key)
		}
	}

	// ── Pass B: Destructive in-place replaces, hook activation, injections, & settings ─
	for _, phc := range replaceHCs {
		if stor == nil {
			return partialMutation, errHarnessConfigStorageNotConfigured
		}
		existing := hcBySlug[phc.Entry.Slug]
		cp := *existing
		if phc.Entry.Name != "" {
			cp.Name = phc.Entry.Name
		}
		cp.DisplayName = phc.Entry.DisplayName
		cp.Description = phc.Entry.Description
		cp.UpdatedBy = callerID
		if cp.StoragePath == "" {
			storagePath := s.harnessConfigBlobStoragePath(&cp)
			cp.StoragePath = storagePath
			cp.StorageBucket = stor.Bucket()
			cp.StorageURI = storage.StorageURIForPath(storageProviderOf(stor), stor.Bucket(), storagePath)
		}
		partialMutation = true
		if err := uploadAndCommitHarnessConfig(s, ctx, stor, bundle, &cp, phc, false); err != nil {
			return partialMutation, fmt.Errorf("replace harness config %q: %w", phc.Entry.Slug, err)
		}
		provenance = append(provenance, store.AppResourceProvenance{
			Kind: "harness-config", ID: existing.ID, AppSlug: phc.OriginalSlug,
		})
	}

	for _, pt := range replaceTmpls {
		if stor == nil {
			return partialMutation, errTemplateStorageNotConfigured
		}
		existing := tmplBySlug[pt.Entry.Slug]
		cp := *existing
		if pt.Entry.Name != "" {
			cp.Name = pt.Entry.Name
		}
		cp.DisplayName = pt.Entry.DisplayName
		cp.Description = pt.Entry.Description
		cp.UpdatedBy = callerID
		origSlug := pt.OriginalSlug
		if origSlug == "" {
			origSlug = pt.Entry.Slug
		}
		sourceCommit := ""
		if rt, ok := resolvedBySlug[origSlug]; ok {
			cp.SourceURL = rt.URI
			sourceCommit = rt.Commit
		} else {
			cp.SourceURL = ""
		}
		if cp.StoragePath == "" {
			storagePath := s.templateBlobStoragePath(&cp)
			cp.StoragePath = storagePath
			cp.StorageBucket = stor.Bucket()
			cp.StorageURI = storage.StorageURIForPath(storageProviderOf(stor), stor.Bucket(), storagePath)
		}
		partialMutation = true
		if err := uploadAndCommitTemplate(s, ctx, stor, bundle, &cp, pt, false, sourceCommit); err != nil {
			return partialMutation, fmt.Errorf("replace template %q: %w", pt.Entry.Slug, err)
		}
		provenance = append(provenance, store.AppResourceProvenance{
			Kind: "template", ID: existing.ID, AppSlug: pt.OriginalSlug,
		})
	}

	for _, ps := range replaceSkills {
		if stor == nil {
			return partialMutation, errors.New("storage not configured")
		}
		existing := skillBySlug[ps.Entry.Slug]
		cp := *existing
		cp.Description = ps.Entry.Description
		cp.Tags = append([]string(nil), ps.Entry.Tags...)
		cp.UpdatedBy = callerID
		partialMutation = true
		if err := s.store.UpdateSkill(ctx, &cp); err != nil {
			return partialMutation, fmt.Errorf("replace skill %q: %w", ps.Entry.Slug, err)
		}
		if err := syncSkillVersionsForAttach(s, ctx, stor, bundle, &cp, ps, callerID); err != nil {
			return partialMutation, err
		}
		provenance = append(provenance, store.AppResourceProvenance{
			Kind: "skill", ID: existing.ID, AppSlug: ps.OriginalSlug,
		})
	}

	for _, m := range replaceEnvMerges {
		existing, err := s.store.GetEnvVar(ctx, m.Key, store.ScopeProject, project.ID)
		if err != nil {
			return partialMutation, fmt.Errorf("get env var %q for replace: %w", m.Key, err)
		}
		if existing.Sensitive {
			return partialMutation, fmt.Errorf("refusing to replace sensitive env var %q", m.Key)
		}
		evDef := plannedEnvByKey[m.Key]
		existing.Value = m.Effective
		if evDef.Description != "" {
			existing.Description = evDef.Description
		}
		if evDef.InjectionMode != "" {
			existing.InjectionMode = evDef.InjectionMode
		}
		partialMutation = true
		if err := s.store.UpdateEnvVar(ctx, existing); err != nil {
			return partialMutation, fmt.Errorf("replace env var %q: %w", m.Key, err)
		}
		provenance = append(provenance, store.AppResourceProvenance{
			Kind: "env-var", Key: m.Key,
		})
	}

	if ip.PreStartHook != nil {
		ph := ip.PreStartHook
		if existing, ok := hookBySlug[ph.Entry.Slug]; ok {
			switch ph.Resolution {
			case "adopt":
				if existing.Status != store.ProjectPreStartHookStatusActive {
					partialMutation = true
					if _, err := s.store.ActivateProjectPreStartHook(ctx, existing.ID, project.ID); err != nil {
						return partialMutation, fmt.Errorf("activate adopted pre-start hook %q: %w", existing.ID, err)
					}
				}
				provenance = append(provenance, store.AppResourceProvenance{
					Kind: "pre-start-hook", ID: existing.ID, AppSlug: ph.OriginalSlug,
				})
			case "replace":
				cp := *existing
				name := ph.Entry.Name
				if name == "" {
					name = ph.Entry.Slug
				}
				cp.Name = name
				cp.Description = ph.Entry.Description
				cp.Script = ph.Script
				cp.UpdatedBy = callerID
				partialMutation = true
				if _, err := s.store.UpdateProjectPreStartHook(ctx, &cp); err != nil {
					return partialMutation, fmt.Errorf("replace pre-start hook %q: %w", ph.Entry.Slug, err)
				}
				if _, err := s.store.ActivateProjectPreStartHook(ctx, cp.ID, project.ID); err != nil {
					return partialMutation, fmt.Errorf("activate replaced pre-start hook %q: %w", cp.ID, err)
				}
				provenance = append(provenance, store.AppResourceProvenance{
					Kind: "pre-start-hook", ID: existing.ID, AppSlug: ph.OriginalSlug,
				})
			default:
				return partialMutation, fmt.Errorf("%w: pre-start-hook %q already exists without adopt or replace resolution", errAttachConflict, ph.Entry.Slug)
			}
		} else {
			name := ph.Entry.Name
			if name == "" {
				name = ph.Entry.Slug
			}
			newHook := &store.ProjectPreStartHook{
				ID:          api.NewUUID(),
				Scope:       store.PreStartHookScopeProject,
				ProjectID:   project.ID,
				Name:        name,
				Slug:        ph.Entry.Slug,
				Description: ph.Entry.Description,
				Script:      ph.Script,
				Status:      store.ProjectPreStartHookStatusActive,
				CreatedBy:   callerID,
				UpdatedBy:   callerID,
				ManagedBy:   store.ManagedByApp,
				AppSlug:     ph.OriginalSlug,
			}
			if ph.Resolution == "replace" {
				// Creating & activating archives an existing active user hook.
				partialMutation = true
			}
			created, err := s.store.CreateProjectPreStartHook(ctx, newHook)
			if err != nil {
				return partialMutation, fmt.Errorf("create pre-start hook %q: %w", ph.Entry.Slug, err)
			}
			hookID := newHook.ID
			if created != nil && created.ID != "" {
				hookID = created.ID
			}
			if !partialMutation {
				rollbacks = append(rollbacks, func(c context.Context) {
					_ = s.store.DeleteProjectPreStartHook(c, hookID, project.ID)
				})
			}
			if _, err := s.store.ActivateProjectPreStartHook(ctx, hookID, project.ID); err != nil {
				return partialMutation, fmt.Errorf("activate pre-start hook %q: %w", hookID, err)
			}
		}
	}

	// Skill injections and project settings run after hook creation/activation
	// and mark partialMutation=true before writing so any subsequent failure
	// transitions the binding to apply_state=failed rather than claiming clean rollback.
	if len(ip.SkillInjections) > 0 {
		partialMutation = true
		if err := s.upgradeProjectSkillInjections(ctx, project.ID, ip.SkillInjections, callerID); err != nil {
			return partialMutation, fmt.Errorf("skill injections: %w", err)
		}
	}

	if len(plan.Settings) > 0 {
		partialMutation = true
		if err := s.upgradeProjectSettings(ctx, project, plan.Settings); err != nil {
			return partialMutation, fmt.Errorf("settings: %w", err)
		}
	}

	// ── Pass C: Transactional provenance adoption ────────────────────────
	if len(provenance) > 0 {
		if err := s.store.SetProjectAppResourceProvenance(ctx, project.ID, provenance); err != nil {
			return partialMutation, fmt.Errorf("set app resource provenance: %w", err)
		}
	}

	return partialMutation, nil
}

func uploadAndCommitHarnessConfig(
	s *Server,
	ctx context.Context,
	stor storage.Storage,
	bundle *projectbundle.Bundle,
	target *store.HarnessConfig,
	phc projecttransfer.PlannedHarnessConfig,
	create bool,
) error {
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
	return s.commitHarnessConfigFiles(ctx, target, nextFiles, harnessConfigCommitOpts{
		create:  create,
		written: written,
	})
}

func uploadAndCommitTemplate(
	s *Server,
	ctx context.Context,
	stor storage.Storage,
	bundle *projectbundle.Bundle,
	target *store.Template,
	pt projecttransfer.PlannedTemplate,
	create bool,
	sourceCommit string,
) error {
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
	return s.commitTemplateFiles(ctx, target, nextFiles, commitOpts{
		create:          create,
		written:         written,
		setSourceCommit: true,
		sourceCommit:    sourceCommit,
	})
}

// resolveURITemplatesForApp resolves any external templates[].uri entries in
// rawBundle using the Hub's GitHub fetch client, import source policy, shared
// import fetch gate, and caller-supplied credential selector. Implemented as a
// package-level function to keep (*Server) method count unchanged.
func resolveURITemplatesForApp(
	s *Server,
	ctx context.Context,
	appDir string,
	rawBundle *projectbundle.Bundle,
	rawIdx projectbundle.Index,
	credFor func(ctx context.Context, owner, repo string) githubfetch.Credential,
) (*appbinding.StageURITemplatesResult, error) {
	lim := s.templateReimportLimits()
	return appbinding.ResolveAndStageURITemplates(ctx, appDir, rawBundle, rawIdx, appbinding.URITemplateResolveOptions{
		Client:       s.getImportGitHubClient(lim),
		FetchLimits:  lim,
		SourceLimits: projectbundle.DefaultSourceLimits(),
		AcquireFetchGate: func(c context.Context) (func(), error) {
			return s.importFetchGateFor().tryAcquire(c)
		},
		CheckImportSource: func(sourceURL string) error {
			_, err := s.checkImportSource(sourceURL)
			return err
		},
		CredentialFor: credFor,
		MapFetchError: mapTemplateURIFetchError,
	})
}

// preProjectURITemplateCredFor returns the D2 user-then-hub credential selector
// for pre-project import (POST /api/v1/projects/import).
func preProjectURITemplateCredFor(s *Server, userIdent UserIdentity) func(ctx context.Context, owner, repo string) githubfetch.Credential {
	userID := ""
	if userIdent != nil {
		userID = userIdent.ID()
	}
	return func(ctx context.Context, owner, repo string) githubfetch.Credential {
		return s.githubCredential(ctx, ghCredRequest{
			Scope:     scmScopeUserThenHub,
			ScopeID:   userID,
			Owner:     owner,
			Repo:      repo,
			Requester: userIdent,
		})
	}
}

// projectURITemplateCredFor returns the D3 project-scope credential selector
// (with AllowExtraRepos: true) for attach, upgrade, and sync.
func projectURITemplateCredFor(s *Server, projectID string) func(ctx context.Context, owner, repo string) githubfetch.Credential {
	return func(ctx context.Context, owner, repo string) githubfetch.Credential {
		return s.githubCredential(ctx, ghCredRequest{
			Scope:           store.TemplateScopeProject,
			ScopeID:         projectID,
			Owner:           owner,
			Repo:            repo,
			AllowExtraRepos: true,
		})
	}
}

// mapTemplateURIFetchError maps a GitHub fetch error for a templates[].uri
// entry through mapSCMImportError and prefixes the caller-safe message with
// the failing template slug and normalized URI (never echoing tokens or query
// strings).
func mapTemplateURIFetchError(slug, normalizedURI string, err error) error {
	mapped := mapSCMImportError(err, scm.GitHub)
	var ife *importFetchError
	if errors.As(mapped, &ife) {
		return &importFetchError{
			Kind:       ife.Kind,
			RetryAfter: ife.RetryAfter,
			Message:    fmt.Sprintf("template %q (%s): %s", slug, normalizedURI, ife.Message),
			wrapped:    ife.wrapped,
		}
	}
	return fmt.Errorf("template %q (%s): %w", slug, normalizedURI, mapped)
}

func writeURITemplateStageError(s *Server, w http.ResponseWriter, err error) {
	if writeBundleError(w, err) {
		return
	}
	s.writeRemoteProjectImportFetchError(w, err)
}

func resolvedTemplateBySlug(resolved []appsnapshot.ResolvedTemplate) map[string]appsnapshot.ResolvedTemplate {
	if len(resolved) == 0 {
		return nil
	}
	m := make(map[string]appsnapshot.ResolvedTemplate, len(resolved))
	for _, rt := range resolved {
		m[rt.Slug] = rt
	}
	return m
}

func syncSkillVersionsForAttach(
	s *Server,
	ctx context.Context,
	stor storage.Storage,
	bundle *projectbundle.Bundle,
	skill *store.Skill,
	ps projecttransfer.PlannedSkill,
	callerID string,
) error {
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
	return nil
}
