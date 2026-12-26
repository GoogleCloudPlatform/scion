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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/keyring"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/google/uuid"
)

func TestAppSurface_WebAndMCPCrossUseRejected(t *testing.T) {
	ctx := context.Background()
	db, _ := testBackends()[0].open(t)
	st := NewStore(db, testBackends()[0].driver)
	if err := st.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	artID := uuid.NewString()
	verID := uuid.NewString()
	v := &Version{
		ID:            verID,
		ArtifactID:    artID,
		Seq:           1,
		Kind:          VersionKindPublish,
		EntryPath:     "index.html",
		CreatedByKind: PrincipalKindAgent,
		CreatedByRef:  "agent-1",
		CreatedAt:     now,
		State:         VersionStatePending,
	}
	if err := st.CreatePending(ctx, &Artifact{
		ID:        artID,
		ScopeKind: ScopeKindProject,
		ScopeRef:  "proj-1",
		OwnerKind: PrincipalKindAgent,
		OwnerRef:  "agent-1",
		Title:     "Surface Isolation App",
		CreatedAt: now,
		UpdatedAt: now,
	}, v, []File{{
		VersionID: verID,
		Path:      "index.html",
		Size:      10,
		SHA256:    strings.Repeat("a", 64),
		MediaType: "text/html",
		Origin:    FileOriginUpload,
	}}, nil); err != nil {
		t.Fatalf("CreatePending: %v", err)
	}
	claim, err := st.ClaimFinalize(ctx, artID, v.Seq, now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("ClaimFinalize: %v", err)
	}
	const contractJSON = `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"checkOwner","label":"Check owner status","mode":"typed","input":{},"output":{"status":{"kind":"string","type":"string","maxLength":200}}}]}`
	if _, _, err := st.FinalizeVersionWithApp(ctx, artID, v.Seq, claim, nil, 0, &AppVersionDecl{
		ProjectID:      "proj-1",
		OwnerAgentID:   "agent-1",
		ManifestDigest: "digest-surface-1",
		ContractJSON:   contractJSON,
	}); err != nil {
		t.Fatalf("FinalizeVersionWithApp: %v", err)
	}

	appPurpose := keyring.NewPurpose("artifact_app_binding_signing_key", func(s []byte) []byte {
		sum := sha256.Sum256(append([]byte("app:"), s...))
		return sum[:]
	})
	keys := AppBindingKeys{
		Ring:    keyring.Legacy("super-secret-ring-material-32bytes").Signing(),
		Purpose: appPurpose,
	}
	local, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, Bucket: "b", LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("storage.NewLocal: %v", err)
	}

	host := &appTestHost{
		kind: PrincipalKindUser,
		ref:  "user-ada",
		perms: map[string]bool{
			PermissionRead:      true,
			PermissionAppInvoke: true,
		},
	}
	svc := NewService(host)
	svc.SetStore(st)
	svc.SetBlobStorage(local, "hub-1")
	ah := &stubAppHost{enabled: true, keys: keys, ownerAvailability: AppOwnerAvailabilityAvailable}
	svc.SetAppHost(ah)
	h := svc.Handler()

	const sharedMountID = "mount-shared-surface-test"

	// 1. Direct HTTP (default surface="web") rejects client-supplied surface="mcp".
	{
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/load",
			bytes.NewBufferString(`{"seq":1,"mountId":"`+sharedMountID+`","surface":"mcp"}`))
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("web HTTP load with surface=mcp: status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
		}
	}

	// 2. Internal MCP adapter context (surface="mcp") rejects client-supplied surface="web".
	{
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/load",
			bytes.NewBufferString(`{"seq":1,"mountId":"`+sharedMountID+`","surface":"web"}`)).
			WithContext(WithExpectedAppSurface(context.Background(), AppSurfaceMCP))
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("mcp adapter load with surface=web: status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
		}
	}

	// 3. Mint a valid Web binding (surface="web") and a valid MCP binding (surface="mcp")
	// for the exact same viewer, artifact, version, and mountId.
	var webLoad appLoadResponse
	{
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/load",
			bytes.NewBufferString(`{"seq":1,"mountId":"`+sharedMountID+`","surface":"web"}`))
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("web load status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &webLoad); err != nil {
			t.Fatalf("decode web load: %v", err)
		}
		claims, err := VerifyAppBinding(keys, webLoad.Binding)
		if err != nil {
			t.Fatalf("VerifyAppBinding(web): %v", err)
		}
		if claims.Surface != AppSurfaceWeb {
			t.Fatalf("web binding surface = %q, want %q", claims.Surface, AppSurfaceWeb)
		}
	}

	var mcpLoad appLoadResponse
	{
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/load",
			bytes.NewBufferString(`{"seq":1,"mountId":"`+sharedMountID+`","surface":"mcp"}`)).
			WithContext(WithExpectedAppSurface(context.Background(), AppSurfaceMCP))
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("mcp load status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &mcpLoad); err != nil {
			t.Fatalf("decode mcp load: %v", err)
		}
		claims, err := VerifyAppBinding(keys, mcpLoad.Binding)
		if err != nil {
			t.Fatalf("VerifyAppBinding(mcp): %v", err)
		}
		if claims.Surface != AppSurfaceMCP {
			t.Fatalf("mcp binding surface = %q, want %q", claims.Surface, AppSurfaceMCP)
		}
	}

	createBody := func(binding string) []byte {
		b, err := json.Marshal(map[string]any{
			"binding":     binding,
			"mountId":     sharedMountID,
			"operationId": uuid.NewString(),
			"action":      "checkOwner",
			"input":       map[string]any{},
		})
		if err != nil {
			t.Fatalf("marshal create body: %v", err)
		}
		return b
	}

	// 4. Cross-use direction A: MCP binding rejected on direct Web HTTP create.
	{
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/requests", bytes.NewReader(createBody(mcpLoad.Binding)))
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("mcp binding on web create: status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
		}
	}

	// 5. Cross-use direction B: Web binding rejected on MCP adapter create.
	{
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/requests", bytes.NewReader(createBody(webLoad.Binding))).
			WithContext(WithExpectedAppSurface(context.Background(), AppSurfaceMCP))
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("web binding on mcp create: status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
		}
	}

	// Confirm ZERO requests were admitted from either cross-use attempt.
	{
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, RouteByID+artID+"/app/requests?version=1", nil)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("list requests status = %d, want 200", rec.Code)
		}
		var hist appViewerHistoryResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &hist); err != nil {
			t.Fatalf("decode history: %v", err)
		}
		if len(hist.Requests) != 0 {
			t.Fatalf("cross-use admitted %d requests, want 0", len(hist.Requests))
		}
	}

	// 6. Same-surface bindings succeed on their respective paths.
	{
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/requests", bytes.NewReader(createBody(webLoad.Binding)))
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("web binding on web create: status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
		}
	}
	{
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/requests", bytes.NewReader(createBody(mcpLoad.Binding))).
			WithContext(WithExpectedAppSurface(context.Background(), AppSurfaceMCP))
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("mcp binding on mcp create: status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
		}
	}
}
