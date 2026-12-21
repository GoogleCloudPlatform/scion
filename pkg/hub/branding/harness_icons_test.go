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
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubHarnessIconsBackend struct {
	overrides map[string]HarnessIconOverride
	defaults  map[string]PackageHarnessIconDefault
	putErr    error
	delErr    error
}

func (s *stubHarnessIconsBackend) GetHarnessIconsState(_ context.Context) (*HarnessIconsCollectionResponse, error) {
	return &HarnessIconsCollectionResponse{
		Overrides:       s.overrides,
		PackageDefaults: s.defaults,
		Budget: HarnessIconsBudget{
			UsedBytes: 128,
			MaxBytes:  config.MaxBrandTotalBytes,
			UsedCount: len(s.overrides) + len(s.defaults),
			MaxCount:  config.MaxBrandHarnessIcons,
		},
	}, nil
}

func (s *stubHarnessIconsBackend) PutHarnessIconOverride(_ context.Context, key, dataURL, _ string) (*HarnessIconByKeyResponse, error) {
	if s.putErr != nil {
		return nil, s.putErr
	}
	u, mt, nbytes, _, err := config.BrandHarnessDataURIInfo(dataURL, key)
	if err != nil {
		return nil, &ValidationError{Message: err.Error()}
	}
	if s.overrides == nil {
		s.overrides = make(map[string]HarnessIconOverride)
	}
	s.overrides[key] = HarnessIconOverride{DataURL: dataURL, MediaType: mt, Bytes: nbytes, URL: u}
	state, _ := s.GetHarnessIconsState(context.Background())
	return BuildHarnessIconByKeyResponse(key, state), nil
}

func (s *stubHarnessIconsBackend) DeleteHarnessIconOverride(_ context.Context, key, _ string) (*HarnessIconByKeyResponse, error) {
	if s.delErr != nil {
		return nil, s.delErr
	}
	delete(s.overrides, key)
	state, _ := s.GetHarnessIconsState(context.Background())
	return BuildHarnessIconByKeyResponse(key, state), nil
}

func TestHandleHarnessIconsCollection_AndByKey(t *testing.T) {
	svg := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16"><circle cx="8" cy="8" r="6" fill="#000"/></svg>`
	dataURI := "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(svg))

	backend := &stubHarnessIconsBackend{
		overrides: map[string]HarnessIconOverride{},
		defaults: map[string]PackageHarnessIconDefault{
			"custom-h": {
				URL:        "/brand/harness/custom-h?v=12345678",
				ConfigID:   "cfg-1",
				ConfigName: "custom-h",
				ConfigSlug: "custom-h",
				LogoPath:   "logo.svg",
			},
		},
	}

	mux := http.NewServeMux()
	byKey := HandleHarnessIconByKey(backend, func(context.Context) string { return "admin@example.com" })
	mux.HandleFunc("GET /api/v1/admin/branding/harness-icons", HandleHarnessIconsCollection(backend))
	mux.HandleFunc("GET /api/v1/admin/branding/harness-icons/{key}", byKey)
	mux.HandleFunc("PUT /api/v1/admin/branding/harness-icons/{key}", byKey)
	mux.HandleFunc("DELETE /api/v1/admin/branding/harness-icons/{key}", byKey)

	t.Run("GET collection returns package defaults and budget", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/branding/harness-icons", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		var resp HarnessIconsCollectionResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Contains(t, resp.PackageDefaults, "custom-h")
		assert.Equal(t, config.MaxBrandTotalBytes, resp.Budget.MaxBytes)
	})

	t.Run("GET by key shows package default before override", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/branding/harness-icons/custom-h", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		var resp HarnessIconByKeyResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "package", resp.EffectiveSource)
		assert.Equal(t, "/brand/harness/custom-h?v=12345678", resp.EffectiveURL)
		assert.Nil(t, resp.Override)
		require.NotNil(t, resp.PackageDefault)
	})

	t.Run("PUT override shadows package default and DELETE reveals it again", func(t *testing.T) {
		body, _ := json.Marshal(map[string]string{"dataUrl": dataURI})
		req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/branding/harness-icons/custom-h", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		var putResp HarnessIconByKeyResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &putResp))
		assert.Equal(t, "override", putResp.EffectiveSource)
		require.NotNil(t, putResp.Override)
		require.NotNil(t, putResp.PackageDefault)

		delReq := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/branding/harness-icons/custom-h", nil)
		delRec := httptest.NewRecorder()
		mux.ServeHTTP(delRec, delReq)
		require.Equal(t, http.StatusOK, delRec.Code)
		var delResp HarnessIconByKeyResponse
		require.NoError(t, json.Unmarshal(delRec.Body.Bytes(), &delResp))
		assert.Equal(t, "package", delResp.EffectiveSource)
		assert.Equal(t, "/brand/harness/custom-h?v=12345678", delResp.EffectiveURL)
		assert.Nil(t, delResp.Override)
	})

	t.Run("rejects invalid key and percent-encoded RawPath", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/branding/harness-icons/INVALID_KEY", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)

		rawReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/branding/harness-icons/custom%2Dh", nil)
		rawRec := httptest.NewRecorder()
		mux.ServeHTTP(rawRec, rawReq)
		assert.Equal(t, http.StatusBadRequest, rawRec.Code)
	})

	t.Run("rejects oversized PUT body with 413", func(t *testing.T) {
		huge := `{"dataUrl":"data:image/png;base64,` + strings.Repeat("A", int(maxHarnessIconPutBodyBytes)+1024) + `"}`
		req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/branding/harness-icons/custom-h", strings.NewReader(huge))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	})

	t.Run("maps ConflictError to 409 conflict", func(t *testing.T) {
		backend.putErr = &ConflictError{Message: "concurrent update"}
		defer func() { backend.putErr = nil }()
		body, _ := json.Marshal(map[string]string{"dataUrl": dataURI})
		req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/branding/harness-icons/custom-h", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusConflict, rec.Code)
	})
}
