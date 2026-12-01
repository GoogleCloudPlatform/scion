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

package scim

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
)

// ValidateContentType checks that the request's Content-Type header carries
// application/scim+json or application/json (with optional parameters such as
// charset=utf-8). Missing or unsupported media types return HTTP 415.
func ValidateContentType(r *http.Request) *ProtocolError {
	if r == nil {
		return &ProtocolError{
			Status: http.StatusUnsupportedMediaType,
			Detail: "Content-Type header is required and must be application/scim+json or application/json",
		}
	}
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct == "" {
		return &ProtocolError{
			Status: http.StatusUnsupportedMediaType,
			Detail: "Content-Type header is required and must be application/scim+json or application/json",
		}
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return &ProtocolError{
			Status: http.StatusUnsupportedMediaType,
			Detail: "malformed Content-Type header; expected application/scim+json or application/json",
		}
	}
	if mediaType != MediaType && mediaType != "application/json" {
		return &ProtocolError{
			Status: http.StatusUnsupportedMediaType,
			Detail: fmt.Sprintf("unsupported Content-Type %q; expected application/scim+json or application/json", mediaType),
		}
	}
	return nil
}

// DecodeJSON reads and decodes a single non-null JSON value from r.Body into
// dst using http.MaxBytesReader bounded by maxBytes (defaulting to MaxBodyBytes
// when maxBytes <= 0). Oversized payloads return HTTP 413; empty bodies,
// top-level null, malformed JSON, or trailing tokens return HTTP 400
// invalidSyntax.
func DecodeJSON(w http.ResponseWriter, r *http.Request, dst any, maxBytes int64) *ProtocolError {
	if r == nil || r.Body == nil {
		return &ProtocolError{
			Status:   http.StatusBadRequest,
			ScimType: ScimTypeInvalidSyntax,
			Detail:   "request body is required",
		}
	}
	if maxBytes <= 0 {
		maxBytes = MaxBodyBytes
	}
	limited := http.MaxBytesReader(w, r.Body, maxBytes)
	r.Body = limited

	dec := json.NewDecoder(limited)
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return &ProtocolError{
				Status: http.StatusRequestEntityTooLarge,
				Detail: fmt.Sprintf("request body exceeds maximum allowed size of %d bytes", maxBytes),
			}
		}
		if errors.Is(err, io.EOF) {
			return &ProtocolError{
				Status:   http.StatusBadRequest,
				ScimType: ScimTypeInvalidSyntax,
				Detail:   "request body must not be empty",
			}
		}
		return &ProtocolError{
			Status:   http.StatusBadRequest,
			ScimType: ScimTypeInvalidSyntax,
			Detail:   "malformed JSON request body",
		}
	}

	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return &ProtocolError{
				Status: http.StatusRequestEntityTooLarge,
				Detail: fmt.Sprintf("request body exceeds maximum allowed size of %d bytes", maxBytes),
			}
		}
		return &ProtocolError{
			Status:   http.StatusBadRequest,
			ScimType: ScimTypeInvalidSyntax,
			Detail:   "unexpected trailing data after JSON body",
		}
	}

	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return &ProtocolError{
			Status:   http.StatusBadRequest,
			ScimType: ScimTypeInvalidSyntax,
			Detail:   "request body must not be null",
		}
	}

	if err := json.Unmarshal(raw, dst); err != nil {
		return &ProtocolError{
			Status:   http.StatusBadRequest,
			ScimType: ScimTypeInvalidSyntax,
			Detail:   "malformed JSON request body",
		}
	}
	return nil
}

// WriteJSON serializes payload with the SCIM Content-Type header and
// X-Content-Type-Options: nosniff.
func WriteJSON(w http.ResponseWriter, status int, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		fallback, _ := json.Marshal(ErrorResponse{
			Schemas: []string{SchemaError},
			Status:  "500",
			Detail:  "failed to encode SCIM response",
		})
		w.Header().Set("Content-Type", ContentType)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write(fallback)
		return
	}
	w.Header().Set("Content-Type", ContentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// WriteError writes an RFC 7644 §3.12 SCIM ErrorResponse for err.
func WriteError(w http.ResponseWriter, err *ProtocolError) {
	if err == nil {
		err = &ProtocolError{
			Status: http.StatusInternalServerError,
			Detail: "internal server error",
		}
	}
	status := err.Status
	if status < 400 || status > 599 {
		status = http.StatusInternalServerError
	}
	WriteJSON(w, status, err.Response())
}

// WriteMethodNotAllowed sets the RFC 9110 Allow header and responds with an
// HTTP 405 SCIM ErrorResponse.
func WriteMethodNotAllowed(w http.ResponseWriter, allowed ...string) {
	methods := make([]string, 0, len(allowed))
	seen := make(map[string]struct{}, len(allowed))
	for _, m := range allowed {
		norm := strings.ToUpper(strings.TrimSpace(m))
		if norm == "" {
			continue
		}
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		methods = append(methods, norm)
	}
	w.Header().Set("Allow", strings.Join(methods, ", "))
	WriteError(w, &ProtocolError{
		Status: http.StatusMethodNotAllowed,
		Detail: "HTTP method not allowed",
	})
}
