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

package artifactpacks

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	packfmt "github.com/GoogleCloudPlatform/scion/pkg/artifactpacks"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// CallerIdentity identifies the authenticated caller for audit attribution.
type CallerIdentity struct {
	ID    string
	Email string
}

// ResolvedProject identifies the canonical live project UUID resolved from a route.
type ResolvedProject struct {
	ID   string
	Slug string
}

// Deps supplies Hub server dependencies to the artifactpacks HTTP handlers
// without importing pkg/hub.
type Deps interface {
	PackService() *Service
	RequireHubAdminRead(w http.ResponseWriter, r *http.Request) (CallerIdentity, bool)
	RequireHubAdminWrite(w http.ResponseWriter, r *http.Request) (CallerIdentity, bool)
	RequireProjectAdmin(w http.ResponseWriter, r *http.Request, rawProjectID string) (CallerIdentity, ResolvedProject, bool)
	RequireProjectConsumerRead(w http.ResponseWriter, r *http.Request, rawProjectID string, isSource bool) (CallerIdentity, ResolvedProject, bool)
}

// Handlers exposes HTTP endpoints for Hub-wide and project-private artifact
// build-pack management and consumer discovery/download.
type Handlers struct {
	deps Deps
}

// NewHandlers constructs the artifact build-pack HTTP handlers.
func NewHandlers(deps Deps) *Handlers {
	return &Handlers{deps: deps}
}

// HandleHubAdminRoot dispatches /api/v1/admin/artifact-build-packs and its sub-paths:
//   - GET|HEAD /api/v1/admin/artifact-build-packs
//   - POST     /api/v1/admin/artifact-build-packs/validate
//   - POST     /api/v1/admin/artifact-build-packs/install
//   - POST     /api/v1/admin/artifact-build-packs/{id}/{version}/retire
//   - GET|HEAD /api/v1/admin/artifact-build-packs/{id}/{version}/export
func (h *Handlers) HandleHubAdminRoot(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/admin/artifact-build-packs")
	rest = strings.TrimPrefix(rest, "/")
	h.dispatchAdmin(w, r, rest, store.ArtifactBuildPackScopeHub, "", false)
}

// HandleProjectAdmin dispatches /api/v1/projects/{projectId}/admin/artifact-build-packs[/*].
func (h *Handlers) HandleProjectAdmin(w http.ResponseWriter, r *http.Request, rawProjectID, subPath string) {
	caller, proj, ok := h.deps.RequireProjectAdmin(w, r, rawProjectID)
	if !ok {
		return
	}
	scopeKey, err := store.ArtifactBuildPackScopeKey(proj.ID)
	if err != nil {
		apierr.NotFound(w, "project")
		return
	}
	h.dispatchProjectAdminAuthed(w, r, strings.TrimPrefix(subPath, "/"), scopeKey, proj.ID, caller)
}

func (h *Handlers) dispatchAdmin(w http.ResponseWriter, r *http.Request, rest, scopeKey, projectID string, _ bool) {
	switch {
	case rest == "":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			apierr.MethodNotAllowed(w, r.Method, http.MethodGet, http.MethodHead)
			return
		}
		if _, ok := h.deps.RequireHubAdminRead(w, r); !ok {
			return
		}
		h.serveAdminList(w, r, scopeKey, projectID)

	case rest == "validate":
		if r.Method != http.MethodPost {
			apierr.MethodNotAllowed(w, r.Method, http.MethodPost)
			return
		}
		caller, ok := h.deps.RequireHubAdminWrite(w, r)
		if !ok {
			return
		}
		h.serveAdminValidate(w, r, scopeKey, caller.ID)

	case rest == "install":
		if r.Method != http.MethodPost {
			apierr.MethodNotAllowed(w, r.Method, http.MethodPost)
			return
		}
		caller, ok := h.deps.RequireHubAdminWrite(w, r)
		if !ok {
			return
		}
		h.serveAdminInstall(w, r, scopeKey, projectID, caller.ID)

	default:
		parts := strings.Split(rest, "/")
		if len(parts) != 3 || parts[0] == "" || parts[1] == "" {
			apierr.NotFound(w, "artifact build pack endpoint")
			return
		}
		packID, version, action := parts[0], parts[1], parts[2]
		switch action {
		case "retire":
			if r.Method != http.MethodPost {
				apierr.MethodNotAllowed(w, r.Method, http.MethodPost)
				return
			}
			caller, ok := h.deps.RequireHubAdminWrite(w, r)
			if !ok {
				return
			}
			h.serveAdminRetire(w, r, scopeKey, caller.ID, packID, version)
		case "export":
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				apierr.MethodNotAllowed(w, r.Method, http.MethodGet, http.MethodHead)
				return
			}
			caller, ok := h.deps.RequireHubAdminRead(w, r)
			if !ok {
				return
			}
			h.serveAdminExport(w, r, scopeKey, caller.ID, packID, version)
		default:
			apierr.NotFound(w, "artifact build pack endpoint")
		}
	}
}

func (h *Handlers) dispatchProjectAdminAuthed(w http.ResponseWriter, r *http.Request, rest, scopeKey, projectID string, caller CallerIdentity) {
	switch {
	case rest == "":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			apierr.MethodNotAllowed(w, r.Method, http.MethodGet, http.MethodHead)
			return
		}
		h.serveAdminList(w, r, scopeKey, projectID)

	case rest == "validate":
		if r.Method != http.MethodPost {
			apierr.MethodNotAllowed(w, r.Method, http.MethodPost)
			return
		}
		h.serveAdminValidate(w, r, scopeKey, caller.ID)

	case rest == "install":
		if r.Method != http.MethodPost {
			apierr.MethodNotAllowed(w, r.Method, http.MethodPost)
			return
		}
		h.serveAdminInstall(w, r, scopeKey, projectID, caller.ID)

	default:
		parts := strings.Split(rest, "/")
		if len(parts) != 3 || parts[0] == "" || parts[1] == "" {
			apierr.NotFound(w, "artifact build pack endpoint")
			return
		}
		packID, version, action := parts[0], parts[1], parts[2]
		switch action {
		case "retire":
			if r.Method != http.MethodPost {
				apierr.MethodNotAllowed(w, r.Method, http.MethodPost)
				return
			}
			h.serveAdminRetire(w, r, scopeKey, caller.ID, packID, version)
		case "export":
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				apierr.MethodNotAllowed(w, r.Method, http.MethodGet, http.MethodHead)
				return
			}
			h.serveAdminExport(w, r, scopeKey, caller.ID, packID, version)
		default:
			apierr.NotFound(w, "artifact build pack endpoint")
		}
	}
}

// HandleProjectConsumer dispatches:
//   - GET|HEAD /api/v1/projects/{projectId}/artifact-build-packs
//   - GET|HEAD /api/v1/projects/{projectId}/artifact-build-packs/{scope}/{id}/{version}/source
func (h *Handlers) HandleProjectConsumer(w http.ResponseWriter, r *http.Request, rawProjectID, subPath string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		apierr.MethodNotAllowed(w, r.Method, http.MethodGet, http.MethodHead)
		return
	}
	rest := strings.TrimPrefix(subPath, "/")
	isSource := rest != ""
	caller, proj, ok := h.deps.RequireProjectConsumerRead(w, r, rawProjectID, isSource)
	if !ok {
		return
	}

	if rest == "" {
		scopeFilter := strings.TrimSpace(r.URL.Query().Get("scope"))
		kindFilter := strings.TrimSpace(r.URL.Query().Get("kind"))
		cursor := strings.TrimSpace(r.URL.Query().Get("cursor"))
		limit := DefaultListLimit
		if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
			parsed, err := strconv.Atoi(rawLimit)
			if err != nil || parsed < 1 {
				apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "limit must be a positive integer", nil)
				return
			}
			limit = parsed
		}

		res, err := h.deps.PackService().ListConsumer(r.Context(), proj.ID, scopeFilter, kindFilter, cursor, limit)
		if err != nil {
			switch {
			case errors.Is(err, ErrInvalidCursor), errors.Is(err, ErrInvalidFilter):
				apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, err.Error(), nil)
			default:
				apierr.InternalError(w)
			}
			return
		}
		writeJSON(w, r, http.StatusOK, res)
		return
	}

	parts := strings.Split(rest, "/")
	if len(parts) != 4 || parts[3] != "source" || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		apierr.NotFound(w, "artifact build pack source")
		return
	}
	scope, packID, version := parts[0], parts[1], parts[2]
	dl, err := h.deps.PackService().DownloadConsumer(r.Context(), proj.ID, caller.ID, scope, packID, version)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apierr.NotFound(w, "artifact build pack")
			return
		}
		apierr.InternalError(w)
		return
	}
	writeArchiveDownload(w, r, dl)
}

func (h *Handlers) serveAdminList(w http.ResponseWriter, r *http.Request, scopeKey, projectID string) {
	packs, err := h.deps.PackService().ListAdmin(r.Context(), scopeKey)
	if err != nil {
		apierr.InternalError(w)
		return
	}
	scope, _ := scopeFromKey(scopeKey)
	resp := map[string]any{
		"scope": scope,
		"packs": packs,
	}
	if projectID != "" {
		resp["projectId"] = projectID
	}
	writeJSON(w, r, http.StatusOK, resp)
}

func (h *Handlers) serveAdminValidate(w http.ResponseWriter, r *http.Request, scopeKey, actorID string) {
	raw, ok := readBoundedUpload(w, r)
	if !ok {
		return
	}
	res, status, err := h.deps.PackService().ValidateUpload(r.Context(), scopeKey, actorID, raw)
	if err != nil {
		apierr.InternalError(w)
		return
	}
	writeJSON(w, r, status, res)
}

func (h *Handlers) serveAdminInstall(w http.ResponseWriter, r *http.Request, scopeKey, projectID, actorID string) {
	raw, ok := readBoundedUpload(w, r)
	if !ok {
		return
	}
	expectedDigest := r.Header.Get(HeaderPackDigest)
	ackHeader := r.Header.Get(HeaderPackAcknowledge)

	inst, valErr, status, err := h.deps.PackService().InstallUpload(r.Context(), scopeKey, projectID, actorID, expectedDigest, ackHeader, raw)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrArtifactBuildPackVersionRetired):
			apierr.WriteError(w, http.StatusConflict, "version_retired", "this build pack ID and version was retired and remains reserved", nil)
		case errors.Is(err, store.ErrArtifactBuildPackVersionConflict):
			apierr.WriteError(w, http.StatusConflict, "version_conflict", "different bytes are already installed at this build pack ID and version", nil)
		case errors.Is(err, store.ErrNotFound):
			apierr.NotFound(w, "project")
		default:
			apierr.InternalError(w)
		}
		return
	}
	if valErr != nil {
		writeJSON(w, r, status, valErr)
		return
	}
	writeJSON(w, r, status, inst)
}

func (h *Handlers) serveAdminRetire(w http.ResponseWriter, r *http.Request, scopeKey, actorID, packID, version string) {
	ifMatch := r.Header.Get("If-Match")
	summary, status, err := h.deps.PackService().Retire(r.Context(), scopeKey, actorID, packID, version, ifMatch)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			apierr.NotFound(w, "artifact build pack")
		case errors.Is(err, store.ErrArtifactBuildPackPreconditionFailed):
			apierr.WriteError(w, http.StatusPreconditionFailed, "precondition_failed", "If-Match header must match the installed build pack SHA-256 digest", nil)
		default:
			apierr.InternalError(w)
		}
		return
	}
	writeJSON(w, r, status, map[string]any{"pack": summary})
}

func (h *Handlers) serveAdminExport(w http.ResponseWriter, r *http.Request, scopeKey, actorID, packID, version string) {
	dl, err := h.deps.PackService().ExportAdmin(r.Context(), scopeKey, actorID, packID, version)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apierr.NotFound(w, "artifact build pack")
			return
		}
		apierr.InternalError(w)
		return
	}
	writeArchiveDownload(w, r, dl)
}

func readBoundedUpload(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, packfmt.MaxCompressedBytes+1)
	raw, err := io.ReadAll(io.LimitReader(r.Body, packfmt.MaxCompressedBytes+1))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			apierr.WriteError(w, http.StatusRequestEntityTooLarge, "payload_too_large",
				fmt.Sprintf("archive exceeds maximum compressed size of %d bytes", packfmt.MaxCompressedBytes), nil)
			return nil, false
		}
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "failed to read archive upload body", nil)
		return nil, false
	}
	if len(raw) > packfmt.MaxCompressedBytes {
		apierr.WriteError(w, http.StatusRequestEntityTooLarge, "payload_too_large",
			fmt.Sprintf("archive exceeds maximum compressed size of %d bytes", packfmt.MaxCompressedBytes), nil)
		return nil, false
	}
	return raw, true
}

func writeJSON(w http.ResponseWriter, r *http.Request, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}
	_ = json.NewEncoder(w).Encode(payload)
}

func writeArchiveDownload(w http.ResponseWriter, r *http.Request, dl *DownloadResult) {
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", dl.Filename))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("ETag", fmt.Sprintf("%q", dl.Digest))
	w.Header().Set(HeaderPackDigest, dl.Digest)
	w.Header().Set("Content-Length", strconv.Itoa(len(dl.ArchiveBytes)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(dl.ArchiveBytes)
}
