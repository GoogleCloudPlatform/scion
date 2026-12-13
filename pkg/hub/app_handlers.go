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
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/appsnapshot"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/appbinding"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projecttransfer"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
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
	// application install, upgrade, or sync is attempted on a hosted Hub
	// (design-app.md §4.10 A6, AC-7).
	ErrCodeAppLocalSourceRefused = "app_local_source_refused"
)

// appInstallOptions carries application-binding inputs from handleProjectImport
// into executeProjectImport when req.Application.Bind is true or when importing
// a v1alpha2 reference-exported bundle (manifest.Application.Source != nil).
type appInstallOptions struct {
	ManagedBy       string
	SourceKind      string
	Snapshot        *appsnapshot.BuildResult
	SourceURL       string // sanitized
	SourceRef       string
	SourceCommit    string
	MountName       string
	PathOnPATH      bool
	ReferenceBundle *projectbundle.Bundle
	ReferencePlan   *projecttransfer.ImportPlan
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
