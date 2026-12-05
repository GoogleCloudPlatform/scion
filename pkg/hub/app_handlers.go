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
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/appsnapshot"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/appbinding"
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
)

// appInstallOptions carries application-binding inputs from handleProjectImport
// into executeProjectImport when req.Application.Bind is true.
type appInstallOptions struct {
	ManagedBy    string
	Snapshot     *appsnapshot.BuildResult
	SourceURL    string // sanitized
	SourceRef    string
	SourceCommit string
	MountName    string
	PathOnPATH   bool
}

// applicationsEnabled reports whether Scion Applications are enabled on this
// Hub. Per design §0, project.applications also requires project.template_bundles.
func (s *Server) applicationsEnabled() bool {
	return s.experimentEnabled(experiments.ProjectApplications) &&
		s.experimentEnabled(experiments.ProjectTemplateBundles)
}

func (s *Server) appBindingService() *appbinding.Service {
	return appbinding.NewService(s.store, s.GetStorage(), s.HubID())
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
}

// handleProjectApp serves /api/v1/projects/{id}/app (P8.1: GET only).
// Requires project.applications && project.template_bundles, refuses non-user
// identities with 403, and requires project read permission.
func (s *Server) handleProjectApp(w http.ResponseWriter, r *http.Request, projectID, subPath string) {
	if !s.applicationsEnabled() {
		NotFound(w, "route")
		return
	}
	if subPath != "" {
		NotFound(w, "route")
		return
	}
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}
	if GetBrokerIdentityFromContext(r.Context()) == nil {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Application snapshot endpoints require a runtime broker identity", nil)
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
	if GetBrokerIdentityFromContext(r.Context()) == nil {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Application snapshot endpoints require a runtime broker identity", nil)
		return
	}

	const prefix = "/api/v1/apps/snapshots/"
	digest := strings.TrimPrefix(r.URL.Path, prefix)
	if digest == "" || strings.Contains(digest, "/") {
		BadRequest(w, "invalid snapshot digest path")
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
	writeJSON(w, http.StatusOK, resp)
}
