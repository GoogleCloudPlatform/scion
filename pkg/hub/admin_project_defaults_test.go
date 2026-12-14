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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
)

// newAdminProjectDefaultsServer creates a minimal Server with an
// OperationalSettings backed by the given fakeHubSettingStore. If store is nil,
// no OperationalSettings is set (simulating file/SQLite mode).
func newAdminProjectDefaultsServer(t *testing.T, store *fakeHubSettingStore) *Server {
	t.Helper()
	srv := &Server{}
	if store != nil {
		ops := NewOperationalSettings(store, emptyKoanf(), emptyKoanf())
		if _, err := ops.Refresh(context.Background()); err != nil {
			t.Fatalf("Refresh: %v", err)
		}
		srv.operationalSettings.Store(ops)
	}
	return srv
}

func nonAdminContext(r *http.Request) *http.Request {
	user := NewAuthenticatedUser("u2", "user@example.com", "User", "member", "cli")
	return r.WithContext(contextWithIdentity(r.Context(), user))
}

// --- HTTP-level tests for handleAdminProjectDefaults ---

func TestHandleAdminProjectDefaults_GetCompiledDefault(t *testing.T) {
	// GET with no DB row returns the compiled default: default_scratchpad=true.
	srv := newAdminProjectDefaultsServer(t, newFakeHubSettingStore())

	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/project-defaults", nil)
	req = adminContext(req)
	rr := httptest.NewRecorder()
	srv.handleAdminProjectDefaults(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var body opsettings.ProjectDefaultsSettings
	if err := json.NewDecoder(rr.Body).Decode(&body); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if body.DefaultScratchpad == nil {
		t.Fatal("expected default_scratchpad to be present")
	}
	if *body.DefaultScratchpad != true {
		t.Errorf("expected default_scratchpad=true (compiled default), got %v", *body.DefaultScratchpad)
	}
}

func TestHandleAdminProjectDefaults_PutAndGet(t *testing.T) {
	// PUT {"default_scratchpad": false} then GET verifies the change persisted.
	srv := newAdminProjectDefaultsServer(t, newFakeHubSettingStore())

	// PUT to disable scratchpad.
	putBody := `{"default_scratchpad": false}`
	putReq := httptest.NewRequest(http.MethodPut, "/api/v1/admin/project-defaults",
		bytes.NewBufferString(putBody))
	putReq.Header.Set("Content-Type", "application/json")
	putReq = adminContext(putReq)
	putRR := httptest.NewRecorder()
	srv.handleAdminProjectDefaults(putRR, putReq)

	if putRR.Code != http.StatusOK {
		t.Fatalf("PUT expected 200, got %d: %s", putRR.Code, putRR.Body.String())
	}

	// Verify PUT response contains the resolved value.
	var putResp opsettings.ProjectDefaultsSettings
	if err := json.NewDecoder(putRR.Body).Decode(&putResp); err != nil {
		t.Fatalf("failed to decode PUT response: %v", err)
	}
	if putResp.DefaultScratchpad == nil || *putResp.DefaultScratchpad != false {
		t.Errorf("PUT response: expected default_scratchpad=false, got %v", putResp.DefaultScratchpad)
	}

	// GET to verify persistence.
	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/project-defaults", nil)
	getReq = adminContext(getReq)
	getRR := httptest.NewRecorder()
	srv.handleAdminProjectDefaults(getRR, getReq)

	if getRR.Code != http.StatusOK {
		t.Fatalf("GET expected 200, got %d: %s", getRR.Code, getRR.Body.String())
	}

	var getResp opsettings.ProjectDefaultsSettings
	if err := json.NewDecoder(getRR.Body).Decode(&getResp); err != nil {
		t.Fatalf("failed to decode GET response: %v", err)
	}
	if getResp.DefaultScratchpad == nil || *getResp.DefaultScratchpad != false {
		t.Errorf("GET after PUT: expected default_scratchpad=false, got %v", getResp.DefaultScratchpad)
	}
}

func TestHandleAdminProjectDefaults_PutInvalidPayload(t *testing.T) {
	// PUT with a non-boolean value should return 400.
	srv := newAdminProjectDefaultsServer(t, newFakeHubSettingStore())

	payload := `{"default_scratchpad": "yes"}`
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/project-defaults",
		bytes.NewBufferString(payload))
	req.Header.Set("Content-Type", "application/json")
	req = adminContext(req)
	rr := httptest.NewRecorder()
	srv.handleAdminProjectDefaults(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid payload, got %d: %s", rr.Code, rr.Body.String())
	}
}

// NOTE: Auth gating for handleAdminProjectDefaults (non-admin and unauthenticated
// rejection) is now enforced by routeGuard via Permission metadata, not by inline
// checks. See TestRouteGuardSettingsConversion in routeguard_settings_test.go.

func TestHandleAdminProjectDefaults_MethodNotAllowed(t *testing.T) {
	// DELETE should return 405. POST is now handled as a mutating operation
	// (same as PUT) for the inline write-permission check.
	srv := newAdminProjectDefaultsServer(t, newFakeHubSettingStore())

	for _, method := range []string{http.MethodDelete} {
		req := httptest.NewRequest(method, "/api/v1/admin/project-defaults", nil)
		req = adminContext(req)
		rr := httptest.NewRecorder()
		srv.handleAdminProjectDefaults(rr, req)

		if rr.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s: expected 405, got %d: %s", method, rr.Code, rr.Body.String())
		}
	}
}

func TestHandleAdminProjectDefaults_PutEmptyDocResolvesDefault(t *testing.T) {
	// PUT {} should return the resolved compiled default (default_scratchpad=true),
	// not an empty object.
	srv := newAdminProjectDefaultsServer(t, newFakeHubSettingStore())

	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/project-defaults",
		bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req = adminContext(req)
	rr := httptest.NewRecorder()
	srv.handleAdminProjectDefaults(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp opsettings.ProjectDefaultsSettings
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if resp.DefaultScratchpad == nil {
		t.Fatal("expected default_scratchpad to be present in response")
	}
	if *resp.DefaultScratchpad != true {
		t.Errorf("expected default_scratchpad=true (compiled default), got %v", *resp.DefaultScratchpad)
	}
}

func TestHandleAdminProjectDefaults_FileSQLiteMode_PutNotImplemented(t *testing.T) {
	// In file/SQLite mode (no OperationalSettings), PUT should return 501
	// because there is no persistent storage for this section.
	srv := newAdminProjectDefaultsServer(t, nil) // nil store = file/SQLite mode

	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/project-defaults",
		bytes.NewBufferString(`{"default_scratchpad": false}`))
	req.Header.Set("Content-Type", "application/json")
	req = adminContext(req)
	rr := httptest.NewRecorder()
	srv.handleAdminProjectDefaults(rr, req)

	if rr.Code != http.StatusNotImplemented {
		t.Fatalf("expected 501, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestHandleAdminProjectDefaults_RevisionAndExpectedRevision(t *testing.T) {
	srv := newAdminProjectDefaultsServer(t, newFakeHubSettingStore())

	doGet := func() projectDefaultsResponse {
		t.Helper()
		req := adminContext(httptest.NewRequest(http.MethodGet, "/api/v1/admin/project-defaults", nil))
		rr := httptest.NewRecorder()
		srv.handleAdminProjectDefaults(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		var resp projectDefaultsResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode GET: %v", err)
		}
		return resp
	}

	doPut := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/project-defaults", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req = adminContext(req)
		rr := httptest.NewRecorder()
		srv.handleAdminProjectDefaults(rr, req)
		return rr
	}

	assertConflict := func(rr *httptest.ResponseRecorder, wantExpected, wantCurrent int64) {
		t.Helper()
		if rr.Code != http.StatusConflict {
			t.Fatalf("expected 409, got %d: %s", rr.Code, rr.Body.String())
		}
		var env struct {
			Error struct {
				Code    string `json:"code"`
				Details struct {
					Conflicted []struct {
						Section          string `json:"section"`
						ExpectedRevision int64  `json:"expected_revision"`
						CurrentRevision  int64  `json:"current_revision"`
					} `json:"conflicted"`
				} `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode 409: %v (%s)", err, rr.Body.String())
		}
		if env.Error.Code != ErrCodeRevisionConflict {
			t.Fatalf("error.code = %q, want %q", env.Error.Code, ErrCodeRevisionConflict)
		}
		if len(env.Error.Details.Conflicted) != 1 {
			t.Fatalf("conflicted len = %d, want 1 (%s)", len(env.Error.Details.Conflicted), rr.Body.String())
		}
		c := env.Error.Details.Conflicted[0]
		if c.Section != "project_defaults" || c.ExpectedRevision != wantExpected || c.CurrentRevision != wantCurrent {
			t.Fatalf("conflicted[0] = %+v, want section=project_defaults expected=%d current=%d", c, wantExpected, wantCurrent)
		}
	}

	// 1. Initial GET returns revision 0.
	got := doGet()
	if got.Revision != 0 {
		t.Fatalf("initial GET revision = %d, want 0", got.Revision)
	}

	// 2. PUT with matching expected_revision 0 succeeds and bumps to 1.
	rr := doPut(`{"default_scratchpad":false,"expected_revision":0}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT rev 0 expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var putResp projectDefaultsResponse
	if err := json.NewDecoder(rr.Body).Decode(&putResp); err != nil {
		t.Fatalf("decode PUT: %v", err)
	}
	if putResp.Revision != 1 || putResp.DefaultScratchpad == nil || *putResp.DefaultScratchpad != false {
		t.Fatalf("PUT rev 0 resp = %+v, want revision=1 default_scratchpad=false", putResp)
	}
	if got = doGet(); got.Revision != 1 {
		t.Fatalf("GET after first PUT revision = %d, want 1", got.Revision)
	}

	// 3. PUT with matching expected_revision 1 succeeds and bumps to 2.
	rr = doPut(`{"default_scratchpad":true,"expected_revision":1}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT rev 1 expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if err := json.NewDecoder(rr.Body).Decode(&putResp); err != nil {
		t.Fatalf("decode PUT: %v", err)
	}
	if putResp.Revision != 2 || putResp.DefaultScratchpad == nil || *putResp.DefaultScratchpad != true {
		t.Fatalf("PUT rev 1 resp = %+v, want revision=2 default_scratchpad=true", putResp)
	}

	// 4. PUT with stale expected_revision 1 fails with 409 revision_conflict
	//    and leaves the stored value untouched.
	assertConflict(doPut(`{"default_scratchpad":false,"expected_revision":1}`), 1, 2)
	if got = doGet(); got.Revision != 2 || got.DefaultScratchpad == nil || *got.DefaultScratchpad != true {
		t.Fatalf("after stale PUT, GET = %+v, want revision=2 default_scratchpad=true", got)
	}

	// 5. PUT with stale expected_revision 1 on an unchanged value still conflicts.
	assertConflict(doPut(`{"default_scratchpad":true,"expected_revision":1}`), 1, 2)

	// 6. Negative expected_revision must never bypass CAS.
	assertConflict(doPut(`{"default_scratchpad":false,"expected_revision":-1}`), -1, 2)

	// 7. PUT with matching expected_revision 2 on an unchanged value is a no-op
	//    and keeps revision 2.
	rr = doPut(`{"default_scratchpad":true,"expected_revision":2}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("no-op PUT rev 2 expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if err := json.NewDecoder(rr.Body).Decode(&putResp); err != nil {
		t.Fatalf("decode no-op PUT: %v", err)
	}
	if putResp.Revision != 2 {
		t.Fatalf("no-op PUT revision = %d, want 2", putResp.Revision)
	}

	// 8. PUT without expected_revision preserves backwards-compatible behavior
	//    and bumps revision to 3.
	rr = doPut(`{"default_scratchpad":false}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT without expected_revision expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if err := json.NewDecoder(rr.Body).Decode(&putResp); err != nil {
		t.Fatalf("decode PUT: %v", err)
	}
	if putResp.Revision != 3 || putResp.DefaultScratchpad == nil || *putResp.DefaultScratchpad != false {
		t.Fatalf("PUT without expected_revision resp = %+v, want revision=3 default_scratchpad=false", putResp)
	}

	// 9. Invalid expected_revision type returns 400.
	rr = doPut(`{"default_scratchpad":true,"expected_revision":"two"}`)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("invalid expected_revision expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestHandleAdminProjectDefaults_K8sWithoutSharedDirStorage(t *testing.T) {
	k8sBoot := koanfFromMap(t, map[string]any{
		"active_profile": "default",
		"profiles":       map[string]any{"default": map[string]any{"runtime": "kubernetes"}},
		"runtimes":       map[string]any{"kubernetes": map[string]any{"type": "kubernetes"}},
	})
	ops := NewOperationalSettings(newFakeHubSettingStore(), k8sBoot, emptyKoanf())
	if _, err := ops.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	srv := &Server{}
	srv.operationalSettings.Store(ops)

	// GET with no explicit DB row returns false on K8s without NFS/storageClass.
	getRR := httptest.NewRecorder()
	srv.handleAdminProjectDefaults(getRR, adminContext(httptest.NewRequest(http.MethodGet, "/api/v1/admin/project-defaults", nil)))
	if getRR.Code != http.StatusOK {
		t.Fatalf("GET expected 200, got %d: %s", getRR.Code, getRR.Body.String())
	}
	var got projectDefaultsResponse
	if err := json.NewDecoder(getRR.Body).Decode(&got); err != nil {
		t.Fatalf("decode GET: %v", err)
	}
	if got.DefaultScratchpad == nil || *got.DefaultScratchpad {
		t.Fatalf("GET default_scratchpad = %v, want false", got.DefaultScratchpad)
	}

	// Explicit PUT true overrides the runtime-aware default.
	putTrueReq := adminContext(httptest.NewRequest(http.MethodPut, "/api/v1/admin/project-defaults", bytes.NewBufferString(`{"default_scratchpad":true}`)))
	putTrueReq.Header.Set("Content-Type", "application/json")
	putTrueRR := httptest.NewRecorder()
	srv.handleAdminProjectDefaults(putTrueRR, putTrueReq)
	if putTrueRR.Code != http.StatusOK {
		t.Fatalf("PUT true expected 200, got %d: %s", putTrueRR.Code, putTrueRR.Body.String())
	}
	var putTrueResp projectDefaultsResponse
	if err := json.NewDecoder(putTrueRR.Body).Decode(&putTrueResp); err != nil {
		t.Fatalf("decode PUT true: %v", err)
	}
	if putTrueResp.DefaultScratchpad == nil || !*putTrueResp.DefaultScratchpad {
		t.Fatalf("PUT true resp default_scratchpad = %v, want true", putTrueResp.DefaultScratchpad)
	}

	// PUT {"default_scratchpad": null} clears the override and reverts to false.
	putNullReq := adminContext(httptest.NewRequest(http.MethodPut, "/api/v1/admin/project-defaults", bytes.NewBufferString(`{"default_scratchpad":null}`)))
	putNullReq.Header.Set("Content-Type", "application/json")
	putNullRR := httptest.NewRecorder()
	srv.handleAdminProjectDefaults(putNullRR, putNullReq)
	if putNullRR.Code != http.StatusOK {
		t.Fatalf("PUT null expected 200, got %d: %s", putNullRR.Code, putNullRR.Body.String())
	}
	var putNullResp projectDefaultsResponse
	if err := json.NewDecoder(putNullRR.Body).Decode(&putNullResp); err != nil {
		t.Fatalf("decode PUT null: %v", err)
	}
	if putNullResp.DefaultScratchpad == nil || *putNullResp.DefaultScratchpad {
		t.Fatalf("PUT null resp default_scratchpad = %v, want false", putNullResp.DefaultScratchpad)
	}
}
