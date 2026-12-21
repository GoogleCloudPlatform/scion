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

package branding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
)

// maxHarnessIconPutBodyBytes caps PUT /api/v1/admin/branding/harness-icons/{key}
// at 256 KiB. A single normalised asset is bounded to config.MaxBrandAssetBytes
// (128 KiB decoded), which base64-encodes to ~171 KiB (~174,810 bytes including
// the data: URI prefix and JSON framing), leaving comfortable headroom without
// raising PUT /api/v1/admin/server-config's 1 MiB body limit.
const maxHarnessIconPutBodyBytes int64 = 256 << 10

// ValidationError signals a 422 validation_error from HarnessIconsBackend.
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string { return e.Message }

// ConflictError signals a 409 conflict from HarnessIconsBackend when a
// concurrent branding update exhausted CAS retries.
type ConflictError struct {
	Message string
}

func (e *ConflictError) Error() string { return e.Message }

// HarnessIconOverride describes an explicit admin override stored in
// server.hub.branding.harness_icons[key].
type HarnessIconOverride struct {
	DataURL   string `json:"dataUrl"`
	MediaType string `json:"mediaType"`
	Bytes     int    `json:"bytes"`
	URL       string `json:"url"`
}

// PackageHarnessIconDefault describes a global package-supplied default badge
// logo derived from an active global harness_configs row.
type PackageHarnessIconDefault struct {
	URL        string `json:"url"`
	ConfigID   string `json:"configId"`
	ConfigName string `json:"configName"`
	ConfigSlug string `json:"configSlug"`
	LogoPath   string `json:"logoPath"`
}

// HarnessIconsBudget summarises global branding asset budget usage.
type HarnessIconsBudget struct {
	UsedBytes int `json:"usedBytes"`
	MaxBytes  int `json:"maxBytes"`
	UsedCount int `json:"usedCount"`
	MaxCount  int `json:"maxCount"`
}

// HarnessIconsCollectionResponse is returned by
// GET /api/v1/admin/branding/harness-icons.
type HarnessIconsCollectionResponse struct {
	Overrides       map[string]HarnessIconOverride       `json:"overrides"`
	PackageDefaults map[string]PackageHarnessIconDefault `json:"packageDefaults"`
	Budget          HarnessIconsBudget                   `json:"budget"`
}

// HarnessIconByKeyResponse is returned by
// GET/PUT/DELETE /api/v1/admin/branding/harness-icons/{key}.
type HarnessIconByKeyResponse struct {
	Key             string                     `json:"key"`
	EffectiveSource string                     `json:"effectiveSource"`
	EffectiveURL    string                     `json:"effectiveUrl,omitempty"`
	Override        *HarnessIconOverride       `json:"override,omitempty"`
	PackageDefault  *PackageHarnessIconDefault `json:"packageDefault,omitempty"`
	Budget          HarnessIconsBudget         `json:"budget"`
}

// HarnessIconsBackend bridges pkg/hub/branding HTTP handlers onto the Hub's
// operational settings / file settings store and live branding snapshot.
type HarnessIconsBackend interface {
	GetHarnessIconsState(ctx context.Context) (*HarnessIconsCollectionResponse, error)
	PutHarnessIconOverride(ctx context.Context, key, dataURL, updatedBy string) (*HarnessIconByKeyResponse, error)
	DeleteHarnessIconOverride(ctx context.Context, key, updatedBy string) (*HarnessIconByKeyResponse, error)
}

type putHarnessIconRequest struct {
	DataURL string `json:"dataUrl"`
}

// BuildHarnessIconByKeyResponse extracts the single-key view from a collection
// snapshot.
func BuildHarnessIconByKeyResponse(key string, col *HarnessIconsCollectionResponse) *HarnessIconByKeyResponse {
	resp := &HarnessIconByKeyResponse{
		Key:             key,
		EffectiveSource: "none",
		Budget:          col.Budget,
	}
	if ov, ok := col.Overrides[key]; ok {
		ovCopy := ov
		resp.Override = &ovCopy
		resp.EffectiveSource = "override"
		resp.EffectiveURL = ov.URL
	}
	if pkg, ok := col.PackageDefaults[key]; ok {
		pkgCopy := pkg
		resp.PackageDefault = &pkgCopy
		if resp.EffectiveSource == "none" {
			resp.EffectiveSource = "package"
			resp.EffectiveURL = pkg.URL
		}
	}
	return resp
}

// HandleHarnessIconsCollection handles GET /api/v1/admin/branding/harness-icons.
func HandleHarnessIconsCollection(backend HarnessIconsBackend) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			apierr.WriteError(w, http.StatusMethodNotAllowed, apierr.ErrCodeInvalidRequest, "method not allowed", nil)
			return
		}
		state, err := backend.GetHarnessIconsState(r.Context())
		if err != nil {
			apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError, "failed to load harness icons", nil)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		apierr.WriteJSON(w, http.StatusOK, state)
	}
}

// HandleHarnessIconByKey handles GET, PUT, and DELETE
// /api/v1/admin/branding/harness-icons/{key}.
func HandleHarnessIconByKey(backend HarnessIconsBackend, updatedByFn func(context.Context) string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawPath != "" {
			apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "percent-encoded harness icon key is not allowed", nil)
			return
		}
		key := r.PathValue("key")
		if !config.IsValidBrandHarnessKey(key) {
			apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest,
				fmt.Sprintf("invalid harness icon key %q (must match ^[a-z0-9][a-z0-9_-]{0,63}$)", key), nil)
			return
		}

		updatedBy := ""
		if updatedByFn != nil {
			updatedBy = updatedByFn(r.Context())
		}

		switch r.Method {
		case http.MethodGet:
			state, err := backend.GetHarnessIconsState(r.Context())
			if err != nil {
				apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError, "failed to load harness icon state", nil)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			apierr.WriteJSON(w, http.StatusOK, BuildHarnessIconByKeyResponse(key, state))

		case http.MethodPut:
			if r.Body == nil {
				apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "empty request body", nil)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxHarnessIconPutBodyBytes)
			var req putHarnessIconRequest
			dec := json.NewDecoder(r.Body)
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				if apierr.IsMaxBytesError(err) {
					apierr.WriteError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum size", nil)
					return
				}
				apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "invalid JSON request body", nil)
				return
			}
			var trailing any
			if err := dec.Decode(&trailing); err != io.EOF {
				apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "unexpected trailing data in request body", nil)
				return
			}
			req.DataURL = strings.TrimSpace(req.DataURL)
			if req.DataURL == "" {
				apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "dataUrl is required", nil)
				return
			}

			resp, err := backend.PutHarnessIconOverride(r.Context(), key, req.DataURL, updatedBy)
			if err != nil {
				var valErr *ValidationError
				if errors.As(err, &valErr) {
					apierr.WriteError(w, http.StatusUnprocessableEntity, apierr.ErrCodeValidationError, valErr.Message, nil)
					return
				}
				var conflictErr *ConflictError
				if errors.As(err, &conflictErr) {
					apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict, conflictErr.Message, nil)
					return
				}
				apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError, "failed to save harness icon override", nil)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			apierr.WriteJSON(w, http.StatusOK, resp)

		case http.MethodDelete:
			resp, err := backend.DeleteHarnessIconOverride(r.Context(), key, updatedBy)
			if err != nil {
				var valErr *ValidationError
				if errors.As(err, &valErr) {
					apierr.WriteError(w, http.StatusUnprocessableEntity, apierr.ErrCodeValidationError, valErr.Message, nil)
					return
				}
				var conflictErr *ConflictError
				if errors.As(err, &conflictErr) {
					apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict, conflictErr.Message, nil)
					return
				}
				apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError, "failed to remove harness icon override", nil)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			apierr.WriteJSON(w, http.StatusOK, resp)

		default:
			w.Header().Set("Allow", "GET, PUT, DELETE")
			apierr.WriteError(w, http.StatusMethodNotAllowed, apierr.ErrCodeInvalidRequest, "method not allowed", nil)
		}
	}
}
