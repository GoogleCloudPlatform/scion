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

// Package branding implements hub-side HTTP handlers for branding image
// upload normalisation.
package branding

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
)

const (
	// maxNormalizeBodyBytes caps the multipart request body for
	// POST /api/v1/admin/branding/normalize-asset at MaxBrandRawUploadBytes
	// plus 64 KiB of multipart framing overhead.
	maxNormalizeBodyBytes int64 = config.MaxBrandRawUploadBytes + (64 << 10)

	// maxFormFieldBytes caps small text fields ("slot", "declared_mime") in
	// the multipart form.
	maxFormFieldBytes int64 = 256
)

// NormalizeAssetResponse is the JSON body returned by
// POST /api/v1/admin/branding/normalize-asset.
type NormalizeAssetResponse struct {
	DataURL   string `json:"dataUrl"`
	MediaType string `json:"mediaType"`
	Bytes     int    `json:"bytes"`
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
}

// HandleNormalizeAsset handles POST /api/v1/admin/branding/normalize-asset.
// It accepts a multipart/form-data upload containing:
//   - "slot": canonical branding slot name (e.g. "logo-light", "icon-192")
//   - "file": raw image bytes (<= config.MaxBrandRawUploadBytes)
//   - "declared_mime" (optional): declared image MIME type; falls back to the
//     file part's Content-Type header when omitted.
//
// Authorization (hub admin, session-only) is enforced by the route guard.
func HandleNormalizeAsset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		apierr.WriteError(w, http.StatusMethodNotAllowed, apierr.ErrCodeInvalidRequest, "method not allowed", nil)
		return
	}

	if r.Body == nil {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "empty request body", nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxNormalizeBodyBytes)

	mr, err := r.MultipartReader()
	if err != nil {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "request must be multipart/form-data", nil)
		return
	}

	var (
		slot         string
		declaredMIME string
		fileMIME     string
		fileBytes    []byte
		sawFile      bool
	)

	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if apierr.IsMaxBytesError(err) {
				apierr.WriteError(w, http.StatusRequestEntityTooLarge, "payload_too_large",
					fmt.Sprintf("uploaded image exceeds maximum raw upload cap of %d MiB", config.MaxBrandRawUploadBytes>>20), nil)
				return
			}
			apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "malformed multipart/form-data body", nil)
			return
		}

		name := part.FormName()
		switch name {
		case "slot":
			raw, readErr := io.ReadAll(io.LimitReader(part, maxFormFieldBytes+1))
			_ = part.Close()
			if readErr != nil {
				if apierr.IsMaxBytesError(readErr) {
					apierr.WriteError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum size", nil)
					return
				}
				apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "failed to read slot field", nil)
				return
			}
			if int64(len(raw)) > maxFormFieldBytes {
				apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "slot field too long", nil)
				return
			}
			slot = strings.TrimSpace(string(raw))

		case "declared_mime":
			raw, readErr := io.ReadAll(io.LimitReader(part, maxFormFieldBytes+1))
			_ = part.Close()
			if readErr != nil {
				if apierr.IsMaxBytesError(readErr) {
					apierr.WriteError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum size", nil)
					return
				}
				apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "failed to read declared_mime field", nil)
				return
			}
			if int64(len(raw)) > maxFormFieldBytes {
				apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "declared_mime field too long", nil)
				return
			}
			declaredMIME = strings.TrimSpace(string(raw))

		case "file":
			if sawFile {
				_ = part.Close()
				apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "multiple file parts are not allowed", nil)
				return
			}
			sawFile = true
			fileMIME = part.Header.Get("Content-Type")
			raw, readErr := io.ReadAll(io.LimitReader(part, config.MaxBrandRawUploadBytes+1))
			_ = part.Close()
			if readErr != nil {
				if apierr.IsMaxBytesError(readErr) {
					apierr.WriteError(w, http.StatusRequestEntityTooLarge, "payload_too_large",
						fmt.Sprintf("uploaded image exceeds maximum raw upload cap of %d MiB", config.MaxBrandRawUploadBytes>>20), nil)
					return
				}
				apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "failed to read uploaded file", nil)
				return
			}
			if len(raw) > config.MaxBrandRawUploadBytes {
				apierr.WriteError(w, http.StatusRequestEntityTooLarge, "payload_too_large",
					fmt.Sprintf("uploaded image exceeds maximum raw upload cap of %d MiB", config.MaxBrandRawUploadBytes>>20), nil)
				return
			}
			fileBytes = raw

		default:
			_, _ = io.Copy(io.Discard, io.LimitReader(part, maxFormFieldBytes))
			_ = part.Close()
		}
	}

	if slot == "" {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "missing required form field: slot", nil)
		return
	}
	if !sawFile {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "missing required form field: file", nil)
		return
	}

	mime := declaredMIME
	if mime == "" {
		mime = fileMIME
	}

	normalized, err := config.NormalizeBrandAsset(slot, mime, fileBytes)
	if err != nil {
		apierr.WriteError(w, http.StatusUnprocessableEntity, apierr.ErrCodeValidationError, err.Error(), nil)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	apierr.WriteJSON(w, http.StatusOK, NormalizeAssetResponse{
		DataURL:   normalized.DataURL,
		MediaType: normalized.MediaType,
		Bytes:     len(normalized.Data),
		Width:     normalized.Width,
		Height:    normalized.Height,
	})
}
