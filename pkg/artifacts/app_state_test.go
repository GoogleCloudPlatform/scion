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

//go:build !no_sqlite

package artifacts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/keyring"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/google/uuid"
)

func TestAppManifestStateV1_ValidAndRejections(t *testing.T) {
	validShared := `{
		"schemaVersion": 1,
		"entry": "index.html",
		"state": {
			"scope": "shared",
			"fields": {
				"item_1_done": {"type": "boolean"},
				"item_1_title": {"type": "string", "maxLength": 120},
				"filter": {"enum": ["all", "open", "done"]},
				"completed_count": {"type": "integer", "minimum": 0, "maximum": 1000}
			}
		},
		"actions": [{
			"name": "toggleItem",
			"label": "Toggle item",
			"mode": "typed",
			"input": {"id": {"type": "integer", "minimum": 1, "maximum": 100}},
			"output": {"summary": {"type": "string", "maxLength": 2000}}
		}]
	}`
	c, _, _, err := ParseAndValidateAppManifest([]byte(validShared), "index.html")
	if err != nil {
		t.Fatalf("expected valid shared state manifest, got %v", err)
	}
	if c.State == nil || c.State.Scope != AppStateScopeShared || len(c.State.Fields) != 4 {
		t.Fatalf("unexpected state contract: %+v", c.State)
	}

	validViewer := strings.Replace(validShared, `"scope": "shared"`, `"scope": "viewer"`, 1)
	cv, _, _, err := ParseAndValidateAppManifest([]byte(validViewer), "index.html")
	if err != nil || cv.State == nil || cv.State.Scope != AppStateScopeViewer {
		t.Fatalf("expected valid viewer state manifest, got %+v err=%v", cv, err)
	}

	// 64 fields is allowed; 65 fields is rejected.
	var fields64, fields65 []string
	for i := 1; i <= 65; i++ {
		entry := fmt.Sprintf(`"f%d":{"type":"boolean"}`, i)
		if i <= 64 {
			fields64 = append(fields64, entry)
		}
		fields65 = append(fields65, entry)
	}
	makeManifest := func(stateJSON string) string {
		return fmt.Sprintf(`{"schemaVersion":1,"entry":"index.html","state":%s,"actions":[{"name":"a","label":"A","mode":"typed","input":{"x":{"type":"boolean"}},"output":{"y":{"type":"boolean"}}}]}`, stateJSON)
	}
	if _, _, _, err := ParseAndValidateAppManifest([]byte(makeManifest(`{"scope":"shared","fields":{`+strings.Join(fields64, ",")+`}}`)), "index.html"); err != nil {
		t.Fatalf("64 state fields should be valid, got %v", err)
	}

	cases := []struct {
		name      string
		stateJSON string
	}{
		{"invalid scope", `{"scope":"project","fields":{"a":{"type":"boolean"}}}`},
		{"missing scope", `{"fields":{"a":{"type":"boolean"}}}`},
		{"unknown state member", `{"scope":"shared","extra":true,"fields":{"a":{"type":"boolean"}}}`},
		{"empty fields", `{"scope":"shared","fields":{}}`},
		{"65 fields", `{"scope":"shared","fields":{` + strings.Join(fields65, ",") + `}}`},
		{"string maxLength > 120", `{"scope":"shared","fields":{"title":{"type":"string","maxLength":121}}}`},
		{"string maxLength 0", `{"scope":"shared","fields":{"title":{"type":"string","maxLength":0}}}`},
		{"duplicate state key", `{"scope":"shared","scope":"shared","fields":{"a":{"type":"boolean"}}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, err := ParseAndValidateAppManifest([]byte(makeManifest(tc.stateJSON)), "index.html"); !errors.Is(err, ErrInvalidAppManifest) {
				t.Fatalf("expected ErrInvalidAppManifest, got %v", err)
			}
		})
	}
}

func TestValidateAppStatePayload_ControlFormatAndBounds(t *testing.T) {
	schema := map[string]AppFieldSchema{
		"done":  {Kind: AppFieldKindBoolean, Type: "boolean"},
		"title": {Kind: AppFieldKindString, Type: "string", MaxLength: 120},
		"mode":  {Kind: AppFieldKindEnum, Enum: []string{"all", "open", "done"}},
		"count": {Kind: AppFieldKindInteger, Type: "integer", Minimum: int64Ptr(0), Maximum: int64Ptr(100)},
	}

	canonical, _, err := ValidateAppStatePayload([]byte(`{"title":"Ship Wave 2","mode":"all","done":true,"count":3}`), schema)
	if err != nil {
		t.Fatalf("expected valid state payload, got %v", err)
	}
	if canonical != `{"count":3,"done":true,"mode":"all","title":"Ship Wave 2"}` {
		t.Fatalf("unexpected canonical state: %s", canonical)
	}

	// Empty string is valid plain UTF-8 within maxLength.
	if _, _, err := ValidateAppStatePayload([]byte(`{"title":"","mode":"all","done":false,"count":0}`), schema); err != nil {
		t.Fatalf("expected empty string to be valid, got %v", err)
	}

	// 120-rune string passes; 121-rune string fails.
	ok120 := strings.Repeat("a", 120)
	if _, _, err := ValidateAppStatePayload([]byte(fmt.Sprintf(`{"title":%q,"mode":"all","done":true,"count":1}`, ok120)), schema); err != nil {
		t.Fatalf("expected 120-rune string to pass, got %v", err)
	}
	bad121 := strings.Repeat("a", 121)
	if _, _, err := ValidateAppStatePayload([]byte(fmt.Sprintf(`{"title":%q,"mode":"all","done":true,"count":1}`, bad121)), schema); !errors.Is(err, ErrInvalidAppPayload) {
		t.Fatalf("expected 121-rune string rejection, got %v", err)
	}

	// SEC-12473-1: reject all Unicode control (\p{Cc}) and format/BiDi (\p{Cf}) runes.
	badStrings := []struct {
		name string
		val  string
	}{
		{"newline", "line1\nline2"},
		{"carriage return", "line1\rline2"},
		{"tab", "col1\tcol2"},
		{"escape", "hi\x1b[31m"},
		{"DEL", "hi\x7f"},
		{"C1 control NEL", "hi\u0085there"},
		{"BiDi RLO", "safe\u202eevil"},
		{"BiDi LRI", "safe\u2066text"},
		{"zero-width space", "hi\u200bthere"},
		{"BOM", "\ufefftitle"},
	}
	for _, tc := range badStrings {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]any{
				"done":  true,
				"title": tc.val,
				"mode":  "all",
				"count": 1,
			})
			if _, _, err := ValidateAppStatePayload(raw, schema); !errors.Is(err, ErrInvalidAppPayload) {
				t.Fatalf("expected ErrInvalidAppPayload for %s (%q), got %v", tc.name, tc.val, err)
			}
		})
	}

	// Unknown field, missing field, nested object, and >16 KiB payload.
	if _, _, err := ValidateAppStatePayload([]byte(`{"done":true,"title":"ok","mode":"all","count":1,"extra":1}`), schema); !errors.Is(err, ErrInvalidAppPayload) {
		t.Fatalf("expected unknown field rejection, got %v", err)
	}
	if _, _, err := ValidateAppStatePayload([]byte(`{"done":true,"mode":"all","count":1}`), schema); !errors.Is(err, ErrInvalidAppPayload) {
		t.Fatalf("expected missing field rejection, got %v", err)
	}
	if _, _, err := ValidateAppStatePayload([]byte(`{"done":true,"title":{"nested":1},"mode":"all","count":1}`), schema); !errors.Is(err, ErrInvalidAppPayload) {
		t.Fatalf("expected nested object rejection, got %v", err)
	}

	// Oversized (>16 KiB) payload with many 120-char fields.
	bigSchema := make(map[string]AppFieldSchema, 64)
	bigObj := make(map[string]any, 64)
	for i := 0; i < 64; i++ {
		k := fmt.Sprintf("f%02d", i)
		bigSchema[k] = AppFieldSchema{Kind: AppFieldKindString, Type: "string", MaxLength: 120}
		bigObj[k] = strings.Repeat("é", 120) // 2 bytes/rune * 120 = 240 bytes * 64 > 16 KiB? Wait: 64*240=15360; use 3-byte runes: 64*360=23040 > 16384.
		bigObj[k] = strings.Repeat("中", 120)
	}
	bigRaw, _ := json.Marshal(bigObj)
	if _, _, err := ValidateAppStatePayload(bigRaw, bigSchema); !errors.Is(err, ErrAppPayloadTooLarge) {
		t.Fatalf("expected ErrAppPayloadTooLarge for >16 KiB state, got %v", err)
	}
}

func int64Ptr(v int64) *int64 { return &v }

func publishStatefulAppFixture(t *testing.T, st Store, artID, ownerAgentID, projectID, manifestRaw string, now time.Time) (string, string) {
	t.Helper()
	ctx := context.Background()
	_, digest, contractJSON, err := ParseAndValidateAppManifest([]byte(manifestRaw), "index.html")
	if err != nil {
		t.Fatalf("ParseAndValidateAppManifest: %v", err)
	}
	verID := uuid.NewString()
	v := &Version{
		ID:            verID,
		ArtifactID:    artID,
		Seq:           1,
		Kind:          VersionKindPublish,
		EntryPath:     "index.html",
		CreatedByKind: PrincipalKindAgent,
		CreatedByRef:  ownerAgentID,
		CreatedAt:     now,
		State:         VersionStatePending,
	}
	if err := st.CreatePending(ctx, &Artifact{
		ID:        artID,
		ScopeKind: ScopeKindProject,
		ScopeRef:  projectID,
		OwnerKind: PrincipalKindAgent,
		OwnerRef:  ownerAgentID,
		Title:     "Stateful App",
		CreatedAt: now,
		UpdatedAt: now,
	}, v, []File{{
		VersionID: verID,
		Path:      "index.html",
		Size:      10,
		SHA256:    strings.Repeat("a", 64),
		MediaType: "text/html",
		Origin:    FileOriginUpload,
		Pending:   false,
	}}, nil); err != nil {
		t.Fatalf("CreatePending: %v", err)
	}
	claim, err := st.ClaimFinalize(ctx, artID, 1, now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("ClaimFinalize: %v", err)
	}
	if _, _, err := st.FinalizeVersionWithApp(ctx, artID, 1, claim, nil, 0, &AppVersionDecl{
		ProjectID:      projectID,
		OwnerAgentID:   ownerAgentID,
		ManifestDigest: digest,
		ContractJSON:   contractJSON,
	}); err != nil {
		t.Fatalf("FinalizeVersionWithApp: %v", err)
	}
	return verID, digest
}

func publishNextStatefulAppVersion(t *testing.T, st Store, artID, ownerAgentID, projectID string, seq int, manifestRaw string, now time.Time) string {
	t.Helper()
	ctx := context.Background()
	_, digest, contractJSON, err := ParseAndValidateAppManifest([]byte(manifestRaw), "index.html")
	if err != nil {
		t.Fatalf("ParseAndValidateAppManifest v%d: %v", seq, err)
	}
	verID := uuid.NewString()
	v := &Version{
		ID:            verID,
		ArtifactID:    artID,
		Seq:           seq,
		Kind:          VersionKindPublish,
		EntryPath:     "index.html",
		CreatedByKind: PrincipalKindAgent,
		CreatedByRef:  ownerAgentID,
		CreatedAt:     now,
		State:         VersionStatePending,
	}
	if err := st.CreateVersion(ctx, v, []File{{
		VersionID: verID,
		Path:      "index.html",
		Size:      12,
		SHA256:    strings.Repeat("b", 64),
		MediaType: "text/html",
		Origin:    FileOriginUpload,
		Pending:   false,
	}}, 5); err != nil {
		t.Fatalf("CreateVersion v%d: %v", seq, err)
	}
	claim, err := st.ClaimFinalize(ctx, artID, seq, now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("ClaimFinalize v%d: %v", seq, err)
	}
	if _, _, err := st.FinalizeVersionWithApp(ctx, artID, seq, claim, nil, seq-1, &AppVersionDecl{
		ProjectID:      projectID,
		OwnerAgentID:   ownerAgentID,
		ManifestDigest: digest,
		ContractJSON:   contractJSON,
	}); err != nil {
		t.Fatalf("FinalizeVersionWithApp v%d: %v", seq, err)
	}
	return verID
}

func TestAppState_HTTPAuthzAndScopes(t *testing.T) {
	sharedManifest := `{
		"schemaVersion": 1,
		"entry": "index.html",
		"state": {
			"scope": "shared",
			"fields": {
				"done": {"type": "boolean"},
				"title": {"type": "string", "maxLength": 120}
			}
		},
		"actions": [{
			"name": "toggle",
			"label": "Toggle",
			"mode": "typed",
			"input": {"done": {"type": "boolean"}},
			"output": {"summary": {"type": "string", "maxLength": 2000}}
		}]
	}`
	viewerManifest := strings.Replace(sharedManifest, `"scope": "shared"`, `"scope": "viewer"`, 1)

	for _, tb := range testBackends() {
		t.Run(tb.name, func(t *testing.T) {
			ctx := context.Background()
			db, _ := tb.open(t)
			st := NewStore(db, tb.driver)
			if err := st.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}
			now := time.Now().UTC().Truncate(time.Microsecond)

			sharedArtID := uuid.NewString()
			viewerArtID := uuid.NewString()
			_, _ = publishStatefulAppFixture(t, st, sharedArtID, "agent-1", "proj-1", sharedManifest, now)
			viewerV1ID, viewerV1Digest := publishStatefulAppFixture(t, st, viewerArtID, "agent-1", "proj-1", viewerManifest, now)

			appPurpose := keyring.NewPurpose("artifact_app_binding_signing_key", func(s []byte) []byte {
				sum := sha256.Sum256(append([]byte("app:"), s...))
				return sum[:]
			})
			ring := keyring.Legacy("super-secret-ring-material-32bytes").Signing()
			keys := AppBindingKeys{Ring: ring, Purpose: appPurpose}

			local, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, Bucket: "b", LocalPath: t.TempDir()})
			if err != nil {
				t.Fatalf("storage.NewLocal: %v", err)
			}

			host := &appTestHost{
				perms: map[string]bool{
					PermissionRead:       true,
					PermissionAppInvoke:  true,
					PermissionAppRespond: true,
				},
			}
			ah := &stubAppHost{
				enabled:         true,
				keys:            keys,
				deferredAllowed: true,
			}
			svc := NewService(host)
			svc.SetStore(st)
			svc.SetBlobStorage(local, "hub-1")
			svc.SetAppHost(ah)
			h := svc.Handler()

			// --- 1. Authorization on GET/PUT /app/state: reject non-owners ---
			for _, tc := range []struct {
				name string
				kind string
				ref  string
				home string
			}{
				{"human user", PrincipalKindUser, "user-ada", ""},
				{"sibling agent", PrincipalKindAgent, "agent-2", "proj-1"},
				{"wrong project agent", PrincipalKindAgent, "agent-1", "proj-2"},
				{"broker principal", "broker", "broker-1", ""},
			} {
				host.kind, host.ref, host.home = tc.kind, tc.ref, tc.home
				for _, method := range []string{http.MethodGet, http.MethodPut} {
					body := ""
					if method == http.MethodPut {
						body = `{"done":true,"title":"hijack"}`
					}
					req := httptest.NewRequest(method, RouteByID+sharedArtID+"/app/state", bytes.NewBufferString(body))
					rec := httptest.NewRecorder()
					h.ServeHTTP(rec, req)
					if rec.Code != http.StatusForbidden {
						t.Fatalf("%s %s /app/state = %d %s, want 403", tc.name, method, rec.Code, rec.Body.String())
					}
				}
			}

			// --- 2. Shared scope: owner GET (empty rev 0), PUT (rev 1), GET (rev 1) ---
			host.kind, host.ref, host.home = PrincipalKindAgent, "agent-1", "proj-1"
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, RouteByID+sharedArtID+"/app/state", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET initial shared state = %d %s", rec.Code, rec.Body.String())
			}
			var stResp appStateResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &stResp); err != nil || stResp.Revision != 0 || stResp.Scope != AppStateScopeShared {
				t.Fatalf("unexpected initial state response: %+v err=%v", stResp, err)
			}

			// Reject control/format characters via PUT /app/state (SEC-12473-1).
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, RouteByID+sharedArtID+"/app/state", bytes.NewBufferString(`{"done":true,"title":"bad\u202ebidi"}`)))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("PUT with BiDi char = %d %s, want 400", rec.Code, rec.Body.String())
			}

			// Valid PUT writes revision 1.
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, RouteByID+sharedArtID+"/app/state", bytes.NewBufferString(`{"done":true,"title":"Ship Wave 2"}`)))
			if rec.Code != http.StatusOK {
				t.Fatalf("PUT valid shared state = %d %s", rec.Code, rec.Body.String())
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &stResp); err != nil || stResp.Revision != 1 || string(stResp.State) != `{"done":true,"title":"Ship Wave 2"}` {
				t.Fatalf("unexpected PUT state response: %+v err=%v", stResp, err)
			}

			// Both Ada and Bo see shared state on POST /load even when owner is stopped.
			for _, viewer := range []string{"user-ada", "user-bo"} {
				host.kind, host.ref, host.home = PrincipalKindUser, viewer, ""
				rec = httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+sharedArtID+"/app/load", bytes.NewBufferString(`{"seq":1,"mountId":"m1","surface":"web"}`)))
				if rec.Code != http.StatusOK {
					t.Fatalf("POST /load (%s) = %d %s", viewer, rec.Code, rec.Body.String())
				}
				var loadResp appLoadResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &loadResp); err != nil {
					t.Fatalf("decode loadResp: %v", err)
				}
				if !loadResp.Enabled || loadResp.StateScope != AppStateScopeShared || loadResp.StateRevision != 1 || string(loadResp.State) != `{"done":true,"title":"Ship Wave 2"}` {
					t.Fatalf("unexpected shared /load for %s: %+v", viewer, loadResp)
				}
			}

			// --- 3. Viewer scope: GET/PUT /app/state rejected with 409 ---
			host.kind, host.ref, host.home = PrincipalKindAgent, "agent-1", "proj-1"
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, RouteByID+viewerArtID+"/app/state", nil))
			if rec.Code != http.StatusConflict {
				t.Fatalf("GET viewer-scoped /app/state = %d, want 409", rec.Code)
			}
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, RouteByID+viewerArtID+"/app/state", bytes.NewBufferString(`{"done":true,"title":"nope"}`)))
			if rec.Code != http.StatusConflict {
				t.Fatalf("PUT viewer-scoped /app/state = %d, want 409", rec.Code)
			}

			// --- 4. Viewer scope isolation + atomic respond with state ---
			// Admit request for Ada on viewerArtID.
			adaReq, _, err := st.AdmitAppRequest(ctx, AdmitAppRequestInput{
				ArtifactID:        viewerArtID,
				VersionID:         viewerV1ID,
				Seq:               1,
				ProjectID:         "proj-1",
				ViewerID:          "user-ada",
				TargetAgentID:     "agent-1",
				ManifestDigest:    viewerV1Digest,
				AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-1"}`,
				OperationID:       uuid.NewString(),
				IntentDigest:      "i1",
				Action:            "toggle",
				InputJSON:         `{"done":true}`,
				Now:               now,
			})
			if err != nil {
				t.Fatalf("AdmitAppRequest Ada: %v", err)
			}
			if _, err := st.ClaimNextAppRequest(ctx, "agent-1", "run-1", "broker-1", 30*time.Second, now); err != nil {
				t.Fatalf("ClaimNextAppRequest Ada: %v", err)
			}

			// SEC-12473-3: forbid combining "state" with "error".
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+viewerArtID+"/app/requests/"+adaReq.ID+"/response",
				bytes.NewBufferString(`{"error":"cannot_answer","state":{"done":true,"title":"no"}}`)))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("respond state+error = %d %s, want 400", rec.Code, rec.Body.String())
			}

			// Valid respond with result + state writes Ada's viewer-scoped state.
			respondBody := `{"result":{"summary":"Marked done"},"state":{"done":true,"title":"Ada private item"}}`
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+viewerArtID+"/app/requests/"+adaReq.ID+"/response",
				bytes.NewBufferString(respondBody)))
			if rec.Code != http.StatusOK {
				t.Fatalf("respond with state = %d %s", rec.Code, rec.Body.String())
			}

			// SEC-12473-3: identical replay returns 200 without incrementing state revision.
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+viewerArtID+"/app/requests/"+adaReq.ID+"/response",
				bytes.NewBufferString(respondBody)))
			if rec.Code != http.StatusOK {
				t.Fatalf("identical respond replay = %d %s, want 200", rec.Code, rec.Body.String())
			}

			// SEC-12473-3: replay with same result but DIFFERENT state returns 409 Conflict.
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+viewerArtID+"/app/requests/"+adaReq.ID+"/response",
				bytes.NewBufferString(`{"result":{"summary":"Marked done"},"state":{"done":false,"title":"Changed"}}`)))
			if rec.Code != http.StatusConflict {
				t.Fatalf("conflicting state replay = %d %s, want 409", rec.Code, rec.Body.String())
			}

			// Ada sees her state at revision 1 (unchanged by replay); Bo sees NO state!
			host.kind, host.ref, host.home = PrincipalKindUser, "user-ada", ""
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+viewerArtID+"/app/load", bytes.NewBufferString(`{"seq":1,"mountId":"m-ada","surface":"web"}`)))
			var adaLoad appLoadResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &adaLoad); err != nil {
				t.Fatalf("decode adaLoad: %v", err)
			}
			if adaLoad.StateRevision != 1 || string(adaLoad.State) != `{"done":true,"title":"Ada private item"}` {
				t.Fatalf("unexpected Ada /load: %+v", adaLoad)
			}

			host.kind, host.ref, host.home = PrincipalKindUser, "user-bo", ""
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+viewerArtID+"/app/load", bytes.NewBufferString(`{"seq":1,"mountId":"m-bo","surface":"web"}`)))
			var boLoad appLoadResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &boLoad); err != nil {
				t.Fatalf("decode boLoad: %v", err)
			}
			if len(boLoad.State) != 0 || boLoad.StateRevision != 0 {
				t.Fatalf("cross-viewer leakage! Bo saw state: %+v", boLoad)
			}

			// --- 5. SEC-12473-2: VersionID mismatch on respond with state + fail-closed /load on schema drift ---
			// Admit a v1 request for Bo, then publish v2 with a different state schema.
			boReq, _, err := st.AdmitAppRequest(ctx, AdmitAppRequestInput{
				ArtifactID:        viewerArtID,
				VersionID:         viewerV1ID,
				Seq:               1,
				ProjectID:         "proj-1",
				ViewerID:          "user-bo",
				TargetAgentID:     "agent-1",
				ManifestDigest:    viewerV1Digest,
				AuthoritySnapshot: `{"principalKind":"user","principalId":"user-bo","credentialKind":"session","projectId":"proj-1"}`,
				OperationID:       uuid.NewString(),
				IntentDigest:      "i2",
				Action:            "toggle",
				InputJSON:         `{"done":false}`,
				Now:               now,
			})
			if err != nil {
				t.Fatalf("AdmitAppRequest Bo: %v", err)
			}
			if _, err := st.ClaimNextAppRequest(ctx, "agent-1", "run-1", "broker-1", 30*time.Second, now); err != nil {
				t.Fatalf("ClaimNextAppRequest Bo: %v", err)
			}

			v2Manifest := `{
				"schemaVersion": 1,
				"entry": "index.html",
				"state": {
					"scope": "viewer",
					"fields": {
						"done": {"type": "boolean"},
						"priority": {"enum": ["low", "high"]}
					}
				},
				"actions": [{
					"name": "toggle",
					"label": "Toggle",
					"mode": "typed",
					"input": {"done": {"type": "boolean"}},
					"output": {"summary": {"type": "string", "maxLength": 2000}}
				}]
			}`
			publishNextStatefulAppVersion(t, st, viewerArtID, "agent-1", "proj-1", 2, v2Manifest, now.Add(time.Second))

			// Responding to v1 request with "state" after v2 published returns 409 stale_version.
			host.kind, host.ref, host.home = PrincipalKindAgent, "agent-1", "proj-1"
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+viewerArtID+"/app/requests/"+boReq.ID+"/response",
				bytes.NewBufferString(`{"result":{"summary":"Done"},"state":{"done":false,"title":"stale"}}`)))
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "stale_version") {
				t.Fatalf("stale version respond with state = %d %s, want 409 stale_version", rec.Code, rec.Body.String())
			}

			// Fail-closed /load: Ada's v1 state {"done":true,"title":...} does not match v2 schema
			// (missing "priority", unknown "title"), so /load omits state cleanly.
			host.kind, host.ref, host.home = PrincipalKindUser, "user-ada", ""
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+viewerArtID+"/app/load", bytes.NewBufferString(`{"seq":2,"mountId":"m-ada-v2","surface":"web"}`)))
			if rec.Code != http.StatusOK {
				t.Fatalf("POST /load v2 = %d %s", rec.Code, rec.Body.String())
			}
			var adaLoadV2 appLoadResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &adaLoadV2); err != nil {
				t.Fatalf("decode adaLoadV2: %v", err)
			}
			if !adaLoadV2.Enabled || len(adaLoadV2.State) != 0 || adaLoadV2.StateRevision != 0 {
				t.Fatalf("expected fail-closed omitted state on schema drift, got %+v", adaLoadV2)
			}
		})
	}
}

func TestAppState_LifecyclePurge(t *testing.T) {
	sharedManifest := `{
		"schemaVersion": 1,
		"entry": "index.html",
		"state": {
			"scope": "shared",
			"fields": {"done": {"type": "boolean"}}
		},
		"actions": [{
			"name": "toggle",
			"label": "Toggle",
			"mode": "typed",
			"input": {"done": {"type": "boolean"}},
			"output": {"ok": {"type": "boolean"}}
		}]
	}`

	for _, tb := range testBackends() {
		t.Run(tb.name, func(t *testing.T) {
			ctx := context.Background()
			db, _ := tb.open(t)
			st := NewStore(db, tb.driver)
			if err := st.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}
			now := time.Now().UTC().Truncate(time.Microsecond)

			// 1. TransferOwner purges artifact_app_state.
			artTransfer := uuid.NewString()
			_, _ = publishStatefulAppFixture(t, st, artTransfer, "agent-1", "proj-1", sharedManifest, now)
			if _, err := st.PutSharedAppState(ctx, artTransfer, "agent-1", "proj-1", map[string]any{"done": true}, now); err != nil {
				t.Fatalf("PutSharedAppState transfer: %v", err)
			}
			if _, _, err := st.TransferOwner(ctx, artTransfer, TransferOptions{
				ExpectOwner: Owner{Kind: PrincipalKindAgent, Ref: "agent-1"},
				To:          Owner{Kind: PrincipalKindAgent, Ref: "agent-2"},
				Sponsor:     "user-ada",
			}, &Actor{Kind: PrincipalKindUser, Ref: "user-ada", Authority: AuthorityOwner}, now.Add(time.Second)); err != nil {
				t.Fatalf("TransferOwner: %v", err)
			}
			if _, err := st.GetAppState(ctx, artTransfer, ""); !errors.Is(err, ErrNotFound) {
				t.Fatalf("expected state purged after TransferOwner, got err=%v", err)
			}

			// 2. DeleteArtifact purges artifact_app_state (FK-safe).
			artDel := uuid.NewString()
			_, _ = publishStatefulAppFixture(t, st, artDel, "agent-1", "proj-1", sharedManifest, now)
			if _, err := st.PutSharedAppState(ctx, artDel, "agent-1", "proj-1", map[string]any{"done": true}, now); err != nil {
				t.Fatalf("PutSharedAppState delete: %v", err)
			}
			if _, err := st.DeleteArtifact(ctx, artDel, DeleteOptions{
				Actor: &Actor{Kind: PrincipalKindUser, Ref: "user-ada", Authority: AuthorityOwner},
			}); err != nil {
				t.Fatalf("DeleteArtifact: %v", err)
			}
			if _, err := st.GetAppState(ctx, artDel, ""); !errors.Is(err, ErrNotFound) {
				t.Fatalf("expected state purged after DeleteArtifact, got err=%v", err)
			}

			// 3. RetireScope purges artifact_app_state.
			artRetire := uuid.NewString()
			_, _ = publishStatefulAppFixture(t, st, artRetire, "agent-1", "proj-retire", sharedManifest, now)
			if _, err := st.PutSharedAppState(ctx, artRetire, "agent-1", "proj-retire", map[string]any{"done": true}, now); err != nil {
				t.Fatalf("PutSharedAppState retire: %v", err)
			}
			if _, err := st.RetireScope(ctx, ScopeKindProject, "proj-retire", &Actor{Kind: PrincipalKindUser, Ref: "user-ada", Authority: AuthorityOwner}, 10); err != nil {
				t.Fatalf("RetireScope: %v", err)
			}
			if _, err := st.GetAppState(ctx, artRetire, ""); !errors.Is(err, ErrNotFound) {
				t.Fatalf("expected state purged after RetireScope, got err=%v", err)
			}
		})
	}
}

func TestAppResponseBodyCap_CombinedResultAndState(t *testing.T) {
	if maxAppRespBodyBytes != 2*MaxAppPayloadBytes+4*1024 {
		t.Fatalf("maxAppRespBodyBytes = %d, want %d", maxAppRespBodyBytes, 2*MaxAppPayloadBytes+4*1024)
	}
	// Verify digest distinguishes state presence and changes.
	dNoState := ComputeAppResponseDigest(`{"ok":true}`, "", "")
	dState1 := ComputeAppResponseDigest(`{"ok":true}`, "", `{"done":false}`)
	dState2 := ComputeAppResponseDigest(`{"ok":true}`, "", `{"done":true}`)
	if dNoState == dState1 || dState1 == dState2 {
		t.Fatalf("ComputeAppResponseDigest did not distinguish state: %s / %s / %s", dNoState, dState1, dState2)
	}
}
