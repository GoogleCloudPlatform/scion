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
	Metadata *projecttransfer.ExportMetadataOverride `json:"metadata,omitempty"`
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

	collector := &projecttransfer.Collector{
		ScionVersion: version.Version,
		FilterLabels: func(labels map[string]string) map[string]string {
			return filterPortableProjectLabels(labels, true)
		},
	}
	collected, err := collector.Collect(ctx, &hubExportSource{s: s}, src.ID, req.Metadata)
	if err != nil {
		if writeBundleError(w, err) {
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	var buf bytes.Buffer
	digest, err := projectbundle.Write(&buf, collected.Manifest, collected.Files, s.projectBundleLimits())
	if err != nil {
		if writeBundleError(w, err) {
			return
		}
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to write project bundle: "+err.Error(), nil)
		return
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
	)

	filename := bundleExportFilename(collected.Manifest.Metadata.Name, collected.Manifest.Metadata.Version)
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Scion-Bundle-Digest", digest)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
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
