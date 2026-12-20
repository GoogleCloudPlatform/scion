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

package avatars

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// CallerIdentity identifies the authenticated caller for audit attribution.
type CallerIdentity struct {
	UserID string
	Email  string
}

// Deps supplies Hub server dependencies to the avatars HTTP handlers without
// importing pkg/hub.
type Deps interface {
	AvatarService() *Service
	RequireAuthenticated(w http.ResponseWriter, r *http.Request) (CallerIdentity, bool)
	RequireAdminRead(w http.ResponseWriter, r *http.Request) (CallerIdentity, bool)
	RequireAdminWrite(w http.ResponseWriter, r *http.Request) (CallerIdentity, bool)
}

// Handlers exposes HTTP endpoints for avatar catalog reads, pack export, and
// admin pack staging/installation/deletion.
type Handlers struct {
	deps Deps
}

// NewHandlers constructs the avatars HTTP handlers.
func NewHandlers(deps Deps) *Handlers {
	return &Handlers{deps: deps}
}

// HandleCatalog serves GET /api/v1/avatars/catalog for authenticated callers
// (Appearance settings, agent create/edit picker, template preview, and dynamic
// web rendering of installed custom packs).
func (h *Handlers) HandleCatalog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	if _, ok := h.deps.RequireAuthenticated(w, r); !ok {
		return
	}
	svc := h.deps.AvatarService()
	includeBuiltin := r.URL.Query().Get("include_builtin") == "1" || r.URL.Query().Get("include_builtin") == "true"

	all := svc.ListInstalledPacks(r.Context())
	out := make([]PackEntry, 0, len(all))
	for _, entry := range all {
		cp := entry
		// Built-in pocket-bots geometry is already bundled in the web client;
		// omit its full manifest body unless explicitly requested to keep the
		// catalog payload lean.
		if cp.Builtin && !includeBuiltin {
			cp.Manifest = nil
		}
		out = append(out, cp)
	}
	writeJSONResponse(w, http.StatusOK, map[string]any{
		"packs": out,
	})
}

// HandlePackExport serves GET /api/v1/avatars/packs/{packId}/export[?version=V]
// returning a portable versioned manifest JSON bundle that can be imported
// directly into another Hub.
func (h *Handlers) HandlePackExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	if _, ok := h.deps.RequireAuthenticated(w, r); !ok {
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/avatars/packs/")
	rest = strings.Trim(rest, "/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] != "export" {
		writeAPIError(w, http.StatusNotFound, "not_found", "avatar pack export endpoint not found")
		return
	}
	packID := parts[0]
	version := strings.TrimSpace(r.URL.Query().Get("version"))

	exported, err := h.deps.AvatarService().ExportPack(r.Context(), packID, version)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "not_found", "avatar pack not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "failed to export avatar pack")
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", exported.Filename))
	w.Header().Set("X-Avatar-Pack-Hash", exported.ContentHash)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(exported.CanonicalJSON)
}

// HandleAdminPacks serves GET /api/v1/admin/avatar-packs (list all installed
// packs and versions for admin management).
func (h *Handlers) HandleAdminPacks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	if _, ok := h.deps.RequireAdminRead(w, r); !ok {
		return
	}
	packs := h.deps.AvatarService().ListInstalledPacks(r.Context())
	writeJSONResponse(w, http.StatusOK, map[string]any{
		"packs": packs,
	})
}

// HandleAdminStage serves POST /api/v1/admin/avatar-packs/stage.
// Validates and stages a manifest JSON payload without mutating the active
// catalog, returning a structured validation report + preview payload.
func (h *Handlers) HandleAdminStage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	caller, ok := h.deps.RequireAdminWrite(w, r)
	if !ok {
		return
	}

	// Read up to MaxManifestBytes+1 so oversized payloads are caught cleanly
	// without allocating unbounded memory.
	raw, err := io.ReadAll(io.LimitReader(r.Body, MaxManifestBytes+1))
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return
	}
	if len(raw) > MaxManifestBytes {
		writeJSONResponse(w, http.StatusRequestEntityTooLarge, StageResult{
			Valid: false,
			Errors: []ValidationIssue{{
				Path:    "$",
				Code:    "payload_too_large",
				Message: fmt.Sprintf("manifest payload exceeds maximum size of %d bytes", MaxManifestBytes),
			}},
		})
		return
	}

	res, err := h.deps.AvatarService().StagePack(r.Context(), raw, caller.UserID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "failed to stage avatar pack")
		return
	}
	if res.Conflict {
		writeJSONResponse(w, http.StatusConflict, res)
		return
	}
	if !res.Valid {
		writeJSONResponse(w, http.StatusBadRequest, res)
		return
	}
	writeJSONResponse(w, http.StatusOK, res)
}

// HandleAdminInstall serves POST /api/v1/admin/avatar-packs/install.
// Atomically installs a staged pack into persistent Hub storage.
func (h *Handlers) HandleAdminInstall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	caller, ok := h.deps.RequireAdminWrite(w, r)
	if !ok {
		return
	}

	var req struct {
		StageID string `json:"stageId"`
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || strings.TrimSpace(req.StageID) == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "stageId is required")
		return
	}

	res, err := h.deps.AvatarService().InstallStagedPack(r.Context(), strings.TrimSpace(req.StageID), caller.UserID)
	if err != nil {
		switch {
		case errors.Is(err, ErrStagedPackNotFound):
			writeAPIError(w, http.StatusNotFound, "not_found", err.Error())
		case errors.Is(err, ErrPackVersionConflict):
			writeAPIError(w, http.StatusConflict, "version_conflict", err.Error())
		default:
			writeAPIError(w, http.StatusInternalServerError, "internal_error", "failed to install avatar pack")
		}
		return
	}

	status := http.StatusCreated
	if res.Idempotent {
		status = http.StatusOK
	}
	writeJSONResponse(w, status, res)
}

// HandleAdminPackByID serves DELETE /api/v1/admin/avatar-packs/{packId}?version=V.
func (h *Handlers) HandleAdminPackByID(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		w.Header().Set("Allow", http.MethodDelete)
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	if _, ok := h.deps.RequireAdminWrite(w, r); !ok {
		return
	}
	packID := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/admin/avatar-packs/"), "/")
	if packID == "" || strings.Contains(packID, "/") {
		writeAPIError(w, http.StatusNotFound, "not_found", "avatar pack not found")
		return
	}
	version := strings.TrimSpace(r.URL.Query().Get("version"))
	if version == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "version query parameter is required")
		return
	}

	err := h.deps.AvatarService().DeletePack(r.Context(), packID, version)
	if err != nil {
		switch {
		case errors.Is(err, ErrBuiltinPackReadOnly):
			writeAPIError(w, http.StatusBadRequest, "builtin_read_only", err.Error())
		case errors.Is(err, store.ErrNotFound):
			writeAPIError(w, http.StatusNotFound, "not_found", "avatar pack version not found")
		default:
			writeAPIError(w, http.StatusInternalServerError, "internal_error", "failed to delete avatar pack")
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeJSONResponse(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeAPIError(w http.ResponseWriter, status int, code, message string) {
	writeJSONResponse(w, status, map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": message,
		},
	})
}
