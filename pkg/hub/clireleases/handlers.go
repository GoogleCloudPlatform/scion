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

package clireleases

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// Caller identifies the authenticated principal for audit attribution.
type Caller struct {
	UserID string
	Email  string
}

// Actor returns Email if non-empty, else UserID.
func (c Caller) Actor() string {
	if c.Email != "" {
		return c.Email
	}
	return c.UserID
}

// HandlerDeps supplies auth helpers from pkg/hub to Handlers.
type HandlerDeps interface {
	// RequireUserIdentity enforces that the request carries a human/CLI
	// UserIdentity, returning 401 when unauthenticated and 403 for
	// AgentIdentity, BrokerIdentity, delegated agents, and Broker-OBO.
	RequireUserIdentity(w http.ResponseWriter, r *http.Request) (Caller, bool)
	// AdminCaller extracts the already-authorized admin caller from context.
	AdminCaller(r *http.Request) Caller
}

// Handlers exposes client-facing and admin HTTP endpoints for Hub CLI releases.
type Handlers struct {
	svc  *Service
	deps HandlerDeps
}

// NewHandlers constructs Handlers for svc and deps.
func NewHandlers(svc *Service, deps HandlerDeps) *Handlers {
	return &Handlers{svc: svc, deps: deps}
}

// ---------------------------------------------------------------------------
// Client-facing endpoints (/api/v1/cli-releases/*)
// ---------------------------------------------------------------------------

// HandleManifest serves GET /api/v1/cli-releases/manifest[?tag=<tag>].
func (h *Handlers) HandleManifest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	if _, ok := h.deps.RequireUserIdentity(w, r); !ok {
		return
	}

	tag := strings.TrimSpace(r.URL.Query().Get("tag"))
	if tag != "" {
		if err := ValidateTag(tag); err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "Invalid release tag")
			return
		}
	}

	manifest, err := h.svc.ResolveManifest(r.Context(), tag)
	if err != nil {
		h.writeClientError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	writeJSON(w, http.StatusOK, manifest)
}

// HandleChecksums serves GET /api/v1/cli-releases/{tag}/SHA256SUMS.
func (h *Handlers) HandleChecksums(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	if _, ok := h.deps.RequireUserIdentity(w, r); !ok {
		return
	}

	tag := r.PathValue("tag")
	if err := ValidateTag(tag); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Invalid release tag")
		return
	}

	rc, obj, err := h.svc.OpenChecksums(r.Context(), tag)
	if err != nil {
		h.writeClientError(w, err)
		return
	}
	defer func() { _ = rc.Close() }()

	setHardenedDownloadHeaders(w, "SHA256SUMS")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if obj != nil && obj.Size > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(obj.Size, 10))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, io.LimitReader(rc, MaxChecksumsBytes))
}

// HandleAssetDownload serves GET /api/v1/cli-releases/{tag}/assets/{os}/{arch}.
func (h *Handlers) HandleAssetDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	if _, ok := h.deps.RequireUserIdentity(w, r); !ok {
		return
	}

	tag := r.PathValue("tag")
	goos := r.PathValue("os")
	goarch := r.PathValue("arch")
	if err := ValidateTag(tag); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Invalid release tag")
		return
	}
	if _, ok := LookupTarget(goos, goarch); !ok {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Unsupported platform target")
		return
	}

	rc, obj, target, asset, err := h.svc.OpenAsset(r.Context(), tag, goos, goarch)
	if err != nil {
		h.writeClientError(w, err)
		return
	}
	defer func() { _ = rc.Close() }()

	// Filename always comes from the hardcoded allowlist (target.Filename).
	setHardenedDownloadHeaders(w, target.Filename)
	w.Header().Set("Content-Type", target.ContentType)
	if asset.SHA256 != "" {
		w.Header().Set("ETag", fmt.Sprintf("%q", asset.SHA256))
	}
	size := asset.Size
	if obj != nil && obj.Size > 0 {
		size = obj.Size
	}
	if size > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

func setHardenedDownloadHeaders(w http.ResponseWriter, allowlistedFilename string) {
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", allowlistedFilename))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("Cache-Control", "private, no-store")
}

// writeClientError maps Service errors to generic HTTP responses without ever
// leaking internal storage paths (basePath) or raw upstream URLs.
func (h *Handlers) writeClientError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrInvalidTag):
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Invalid release tag")
	case errors.Is(err, ErrInvalidTarget):
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Unsupported platform target")
	case errors.Is(err, ErrHostingDisabled):
		writeAPIError(w, http.StatusNotFound, "not_found", "CLI release hosting is not enabled")
	case errors.Is(err, ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "not_found", "CLI release or asset not found")
	case errors.Is(err, ErrStorageUnavailable):
		writeAPIError(w, http.StatusServiceUnavailable, "service_unavailable", "CLI release storage is unavailable")
	default:
		h.svc.log().Error("CLI release client request failed", "error", RedactErrorString(err.Error()))
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "Failed to serve CLI release")
	}
}

// ---------------------------------------------------------------------------
// Admin endpoints (/api/v1/admin/maintenance/cli-releases*)
// ---------------------------------------------------------------------------

// HandleAdminGet serves GET /api/v1/admin/maintenance/cli-releases.
func (h *Handlers) HandleAdminGet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	status, err := h.svc.GetAdminStatus(r.Context())
	if err != nil {
		h.svc.log().Error("Failed to read CLI releases admin status", "error", RedactErrorString(err.Error()))
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "Failed to read CLI releases status")
		return
	}
	writeJSON(w, http.StatusOK, status)
}

// HandleAdminPutConfig serves PUT /api/v1/admin/maintenance/cli-releases/config.
func (h *Handlers) HandleAdminPutConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		w.Header().Set("Allow", http.MethodPut)
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	var req UpdateConfigRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<16))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Invalid request body")
		return
	}

	caller := h.deps.AdminCaller(r)
	cfg, rev, err := h.svc.UpdateConfig(r.Context(), req, caller.Actor(), caller.UserID)
	if err != nil {
		h.writeAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"config":          cfg,
		"config_revision": rev,
		"active_tag":      h.svc.ActiveTag(cfg),
	})
}

type mirrorRequest struct {
	Tag string `json:"tag,omitempty"`
}

// HandleAdminMirror serves POST /api/v1/admin/maintenance/cli-releases/mirror.
func (h *Handlers) HandleAdminMirror(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	var req mirrorRequest
	if r.Body != nil {
		dec := json.NewDecoder(io.LimitReader(r.Body, 1<<16))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "Invalid request body")
			return
		}
	}
	tag := strings.TrimSpace(req.Tag)
	if tag != "" {
		if err := ValidateTag(tag); err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "Invalid release tag")
			return
		}
	}

	caller := h.deps.AdminCaller(r)
	rec, err := h.svc.MirrorRelease(r.Context(), tag, caller.Actor(), caller.UserID)
	if err != nil {
		h.writeAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

// HandleAdminUploadAsset serves POST /api/v1/admin/maintenance/cli-releases/{tag}/assets/{os}/{arch}.
func (h *Handlers) HandleAdminUploadAsset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}

	// Cap request body immediately before any read or hashing.
	r.Body = http.MaxBytesReader(w, r.Body, MaxUploadBytes)

	tag := r.PathValue("tag")
	goos := r.PathValue("os")
	goarch := r.PathValue("arch")
	if err := ValidateTag(tag); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Invalid release tag")
		return
	}
	if _, ok := LookupTarget(goos, goarch); !ok {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Unsupported platform target")
		return
	}

	caller := h.deps.AdminCaller(r)
	rec, asset, err := h.svc.UploadAsset(r.Context(), tag, goos, goarch, r.Body, caller.Actor(), caller.UserID)
	if err != nil {
		h.writeAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"release": rec,
		"asset":   asset,
	})
}

// HandleAdminDeleteRelease serves DELETE /api/v1/admin/maintenance/cli-releases/{tag}[?force=true].
func (h *Handlers) HandleAdminDeleteRelease(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		w.Header().Set("Allow", http.MethodDelete)
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}

	tag := r.PathValue("tag")
	if err := ValidateTag(tag); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Invalid release tag")
		return
	}
	force := r.URL.Query().Get("force") == "true" || r.URL.Query().Get("force") == "1"

	caller := h.deps.AdminCaller(r)
	if err := h.svc.DeleteRelease(r.Context(), tag, force, caller.Actor(), caller.UserID); err != nil {
		h.writeAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted": tag,
	})
}

func (h *Handlers) writeAdminError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrInvalidTag):
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Invalid release tag")
	case errors.Is(err, ErrInvalidTarget):
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Unsupported platform target")
	case errors.Is(err, ErrInvalidConfig):
		writeAPIError(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, ErrInvalidArchive):
		writeAPIError(w, http.StatusBadRequest, "invalid_archive", err.Error())
	case errors.Is(err, ErrPayloadTooLarge):
		writeAPIError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "Archive exceeds maximum allowed size (256 MiB)")
	case errors.Is(err, ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "not_found", "CLI release not found")
	case errors.Is(err, ErrConflict):
		writeAPIError(w, http.StatusConflict, "revision_conflict", "CLI releases metadata was modified concurrently; refresh and retry")
	case errors.Is(err, ErrAdminUploadProtected):
		writeAPIError(w, http.StatusConflict, "admin_upload_protected", "Cannot overwrite an admin-uploaded release via GitHub mirror")
	case errors.Is(err, ErrActiveRelease):
		writeAPIError(w, http.StatusConflict, "active_release", "Cannot delete the active CLI release while hosting is enabled unless force=true")
	case errors.Is(err, ErrStorageUnavailable):
		writeAPIError(w, http.StatusServiceUnavailable, "service_unavailable", "CLI release storage is unavailable")
	default:
		h.svc.log().Error("CLI release admin request failed", "error", RedactErrorString(err.Error()))
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "CLI release operation failed")
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAPIError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": message,
		},
	})
}
