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

package scim_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/scim"
)

func TestValidateContentType(t *testing.T) {
	accepted := []string{
		"application/scim+json",
		"application/scim+json; charset=utf-8",
		"APPLICATION/SCIM+JSON; charset=UTF-8",
		"application/json",
		"application/json; charset=utf-8",
	}
	for _, ct := range accepted {
		req := httptest.NewRequest(http.MethodPost, "/scim/v2/Users", nil)
		req.Header.Set("Content-Type", ct)
		if perr := scim.ValidateContentType(req); perr != nil {
			t.Fatalf("ValidateContentType(%q) failed: %v", ct, perr)
		}
	}

	rejected := []string{
		"",
		"text/plain",
		"application/xml",
		"multipart/form-data; boundary=abc",
		"application/scim+json; invalid===",
	}
	for _, ct := range rejected {
		req := httptest.NewRequest(http.MethodPost, "/scim/v2/Users", nil)
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		perr := scim.ValidateContentType(req)
		if perr == nil || perr.Status != http.StatusUnsupportedMediaType {
			t.Fatalf("ValidateContentType(%q) = %v, want 415", ct, perr)
		}
	}
}

func TestDecodeJSON(t *testing.T) {
	t.Run("decodes valid JSON", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/scim/v2/Users", strings.NewReader(`{"userName":"alice@example.com"}`))
		var u scim.User
		if perr := scim.DecodeJSON(rec, req, &u, scim.MaxBodyBytes); perr != nil {
			t.Fatalf("unexpected error: %v", perr)
		}
		if u.UserName != "alice@example.com" {
			t.Fatalf("got userName=%q, want alice@example.com", u.UserName)
		}
	})

	t.Run("oversized body returns 413", func(t *testing.T) {
		rec := httptest.NewRecorder()
		big := `{"userName":"` + strings.Repeat("a", 512) + `"}`
		req := httptest.NewRequest(http.MethodPost, "/scim/v2/Users", strings.NewReader(big))
		var u scim.User
		perr := scim.DecodeJSON(rec, req, &u, 64)
		if perr == nil || perr.Status != http.StatusRequestEntityTooLarge {
			t.Fatalf("got %v, want 413", perr)
		}
	})

	t.Run("malformed JSON returns 400 invalidSyntax", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/scim/v2/Users", strings.NewReader(`{"userName":`))
		var u scim.User
		perr := scim.DecodeJSON(rec, req, &u, scim.MaxBodyBytes)
		if perr == nil || perr.Status != http.StatusBadRequest || perr.ScimType != scim.ScimTypeInvalidSyntax {
			t.Fatalf("got %v, want 400 invalidSyntax", perr)
		}
	})

	t.Run("trailing JSON tokens rejected with 400 invalidSyntax", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/scim/v2/Users", strings.NewReader(`{"userName":"a"}{"userName":"b"}`))
		var u scim.User
		perr := scim.DecodeJSON(rec, req, &u, scim.MaxBodyBytes)
		if perr == nil || perr.Status != http.StatusBadRequest || perr.ScimType != scim.ScimTypeInvalidSyntax {
			t.Fatalf("got %v, want 400 invalidSyntax", perr)
		}
	})

	t.Run("empty body returns 400 invalidSyntax", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/scim/v2/Users", strings.NewReader(""))
		var u scim.User
		perr := scim.DecodeJSON(rec, req, &u, scim.MaxBodyBytes)
		if perr == nil || perr.Status != http.StatusBadRequest || perr.ScimType != scim.ScimTypeInvalidSyntax {
			t.Fatalf("got %v, want 400 invalidSyntax", perr)
		}
	})

	t.Run("valid JSON followed by oversized trailing bytes returns 413", func(t *testing.T) {
		rec := httptest.NewRecorder()
		body := `{"userName":"a"}` + strings.Repeat(" ", 128) + `{"extra":1}`
		req := httptest.NewRequest(http.MethodPost, "/scim/v2/Users", strings.NewReader(body))
		var u scim.User
		perr := scim.DecodeJSON(rec, req, &u, 64)
		if perr == nil || perr.Status != http.StatusRequestEntityTooLarge {
			t.Fatalf("got %v, want 413", perr)
		}
	})

	t.Run("ADV-05 top-level JSON null returns 400 invalidSyntax", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/scim/v2/Users", strings.NewReader("  null  "))
		var u scim.User
		perr := scim.DecodeJSON(rec, req, &u, scim.MaxBodyBytes)
		if perr == nil || perr.Status != http.StatusBadRequest || perr.ScimType != scim.ScimTypeInvalidSyntax {
			t.Fatalf("got %v, want 400 invalidSyntax", perr)
		}
	})
}

func TestWriteJSONAndErrorAndMethodNotAllowed(t *testing.T) {
	t.Run("WriteJSON sets SCIM Content-Type and nosniff", func(t *testing.T) {
		rec := httptest.NewRecorder()
		scim.WriteJSON(rec, http.StatusCreated, scim.User{
			Schemas:  []string{scim.SchemaCoreUser},
			ID:       "u1",
			UserName: "alice@example.com",
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("got status %d, want 201", rec.Code)
		}
		if got := rec.Header().Get("Content-Type"); got != scim.ContentType {
			t.Fatalf("got Content-Type %q, want %q", got, scim.ContentType)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("got X-Content-Type-Options %q, want nosniff", got)
		}
	})

	t.Run("WriteError emits RFC 7644 ErrorResponse with string status", func(t *testing.T) {
		rec := httptest.NewRecorder()
		scim.WriteError(rec, &scim.ProtocolError{
			Status:   http.StatusBadRequest,
			ScimType: scim.ScimTypeInvalidFilter,
			Detail:   "bad filter syntax",
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("got status %d, want 400", rec.Code)
		}
		if got := rec.Header().Get("Content-Type"); got != scim.ContentType {
			t.Fatalf("got Content-Type %q, want %q", got, scim.ContentType)
		}
		var errResp scim.ErrorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
			t.Fatal(err)
		}
		if errResp.Status != "400" || errResp.ScimType != scim.ScimTypeInvalidFilter || errResp.Detail != "bad filter syntax" {
			t.Fatalf("unexpected ErrorResponse: %+v", errResp)
		}
		if len(errResp.Schemas) != 1 || errResp.Schemas[0] != scim.SchemaError {
			t.Fatalf("unexpected error schemas: %v", errResp.Schemas)
		}
	})

	t.Run("WriteMethodNotAllowed sets Allow header and 405 SCIM error", func(t *testing.T) {
		rec := httptest.NewRecorder()
		scim.WriteMethodNotAllowed(rec, http.MethodGet, http.MethodPost)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("got status %d, want 405", rec.Code)
		}
		if got := rec.Header().Get("Allow"); got != "GET, POST" {
			t.Fatalf("got Allow %q, want %q", got, "GET, POST")
		}
		var errResp scim.ErrorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
			t.Fatal(err)
		}
		if errResp.Status != "405" {
			t.Fatalf("got status %q, want 405", errResp.Status)
		}
	})
}
