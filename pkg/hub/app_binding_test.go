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

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projecttransfer"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func enableAppsExperiments(t *testing.T, srv *Server) {
	t.Helper()
	defs := experiments.Default().All()
	active := make([]experiments.Experiment, 0, len(defs))
	for _, e := range defs {
		if e.Name == experiments.ProjectTemplateBundles || e.Name == experiments.ProjectApplications {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	srv.experiments = reg
}

// mintRecordedAgentToken signs an agent token for an unrelated project and
// records its credential row, as the Hub does at agent start, so the token
// authenticates.
func mintRecordedAgentToken(t *testing.T, srv *Server, st store.Store, scopes []AgentTokenScope) string {
	t.Helper()
	tok, cred, err := srv.agentTokenService.SignAgentToken(AgentTokenGrant{
		AgentID:   api.NewUUID(),
		ProjectID: api.NewUUID(),
		Scopes:    scopes,
	}, "")
	if err != nil {
		t.Fatalf("SignAgentToken: %v", err)
	}
	if err := st.CreateAgentCredential(context.Background(), cred); err != nil {
		t.Fatalf("CreateAgentCredential: %v", err)
	}
	return tok
}

func TestProjectApp_InstallAndGuards_P81(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	srv.SetStorage(stor)

	// Create a project, an app-managed template, and a snapshot + binding.
	proj := &store.Project{
		ID:      api.NewUUID(),
		Name:    "app-demo",
		Slug:    "app-demo",
		OwnerID: DevUserID,
	}
	if err := st.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// Build a real snapshot via appbinding service.
	srcDir := t.TempDir()
	mustWrite := func(rel, content string, mode os.FileMode) {
		t.Helper()
		full := filepath.Join(srcDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("scion-project.yaml", `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: hello-app
  version: 0.1.0
application:
  mountName: hello-app
templates:
  - slug: app-worker
    path: templates/app-worker
`, 0o644)
	mustWrite("templates/app-worker/scion-agent.yaml", "default_harness_config: claude\n", 0o644)
	mustWrite("bin/hello", "#!/bin/sh\necho hello\n", 0o755)

	bundle, idx, err := projectbundle.ReadSourceDir(srcDir, projectbundle.DefaultSourceLimits())
	if err != nil {
		t.Fatalf("ReadSourceDir: %v", err)
	}
	defer func() { _ = bundle.Close() }()

	snapRes, err := srv.appBindingService().PlanSnapshot(bundle, idx)
	if err != nil {
		t.Fatalf("PlanSnapshot: %v", err)
	}
	if err := srv.appBindingService().PersistSnapshot(ctx, bundle, snapRes, "https://github.com/org/hello-app", "deadbeef"); err != nil {
		t.Fatalf("PersistSnapshot: %v", err)
	}

	binding, err := srv.appBindingService().BindProject(ctx, &store.ProjectAppBinding{
		ProjectID:  proj.ID,
		SourceKind: store.AppSourceKindSCM,
		SourceURL:  "https://github.com/org/hello-app",
		Ref:        "v0.1.0",
		Commit:     "deadbeef",
		Digest:     snapRes.Digest,
		Name:       "hello-app",
		Version:    "0.1.0",
		MountName:  "hello-app",
		PathOnPATH: true,
		ApplyState: store.AppApplyStateOK,
		UpdatedBy:  DevUserID,
	})
	if err != nil {
		t.Fatalf("BindProject: %v", err)
	}

	appTmpl := &store.Template{
		ID:          api.NewUUID(),
		Name:        "app-worker",
		Slug:        "app-worker",
		Harness:     "claude",
		Scope:       store.TemplateScopeProject,
		ScopeID:     proj.ID,
		ProjectID:   proj.ID,
		Status:      store.TemplateStatusActive,
		Layout:      store.TemplateLayoutBlobs,
		StoragePath: "templates/projects/" + proj.ID + "/app-worker",
		ManagedBy:   store.ManagedByApp,
		CreatedBy:   DevUserID,
	}
	if err := st.CreateTemplate(ctx, appTmpl); err != nil {
		t.Fatalf("CreateTemplate: %v", err)
	}

	// AC-12: With experiment off, GET /api/v1/projects/{id}/app and /api/v1/apps/snapshots/{digest} return 404.
	rec := doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+proj.ID+"/app", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("experiment off GET /projects/{id}/app = %d, want 404", rec.Code)
	}

	// Enable both experiments.
	enableAppsExperiments(t, srv)

	// User read of GET /api/v1/projects/{id}/app succeeds.
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+proj.ID+"/app", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /projects/{id}/app = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var appResp ProjectAppResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &appResp); err != nil {
		t.Fatalf("decode ProjectAppResponse: %v", err)
	}
	if appResp.Binding == nil || appResp.Binding.Digest != binding.Digest {
		t.Fatalf("unexpected binding response: %+v", appResp)
	}

	// AC-8 slice: Template write handlers return 409 app_managed, while GET succeeds.
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/templates/"+appTmpl.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET app-managed template = %d, want 200", rec.Code)
	}

	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{"PUT template", http.MethodPut, "/api/v1/templates/" + appTmpl.ID, map[string]any{"name": "app-worker"}},
		{"PATCH template", http.MethodPatch, "/api/v1/templates/" + appTmpl.ID, map[string]any{"description": "edited"}},
		{"DELETE template", http.MethodDelete, "/api/v1/templates/" + appTmpl.ID, nil},
		{"POST upload", http.MethodPost, "/api/v1/templates/" + appTmpl.ID + "/upload", map[string]any{"files": []any{}}},
		{"POST finalize", http.MethodPost, "/api/v1/templates/" + appTmpl.ID + "/finalize", map[string]any{}},
		{"POST reimport", http.MethodPost, "/api/v1/templates/" + appTmpl.ID + "/reimport", nil},
		{"PUT file", http.MethodPut, "/api/v1/templates/" + appTmpl.ID + "/files/scion-agent.yaml", map[string]any{"content": "default_harness_config: claude\n"}},
		{"DELETE file", http.MethodDelete, "/api/v1/templates/" + appTmpl.ID + "/files/scion-agent.yaml", nil},
		{"POST set-template", http.MethodPost, "/api/v1/projects/" + proj.ID + "/set-template", map[string]any{"isTemplate": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(t, srv, tc.method, tc.path, tc.body)
			if rec.Code != http.StatusConflict {
				t.Fatalf("%s %s = %d (%s), want 409", tc.method, tc.path, rec.Code, rec.Body.String())
			}
			if !bytes.Contains(rec.Body.Bytes(), []byte(ErrCodeAppManaged)) {
				t.Fatalf("%s %s body %s missing %q", tc.method, tc.path, rec.Body.String(), ErrCodeAppManaged)
			}
		})
	}

	// AC-9: Shared-dir create with name colliding with bound mountName returns 409 app_mount_name_conflict.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/shared-dirs", api.SharedDir{Name: "hello-app"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("POST colliding shared-dir = %d (%s), want 409", rec.Code, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(ErrCodeAppMountNameConflict)) {
		t.Fatalf("shared-dir collision body %s missing %q", rec.Body.String(), ErrCodeAppMountNameConflict)
	}

	// Direct call to handleAppSnapshots requires broker identity, enforces
	// broker scoping (404 for an unrelated broker), and returns manifest + blobs
	// for a broker providing for the bound project.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/apps/snapshots/"+snapRes.Digest, nil)
	snapRec := httptest.NewRecorder()
	srv.handleAppSnapshots(snapRec, req)
	if snapRec.Code != http.StatusForbidden {
		t.Fatalf("unauthenticated GET /apps/snapshots/{digest} = %d, want 403", snapRec.Code)
	}
	unscopedReq := req.WithContext(contextWithBrokerIdentity(req.Context(), NewBrokerIdentity(api.NewUUID())))
	snapRec = httptest.NewRecorder()
	srv.handleAppSnapshots(snapRec, unscopedReq)
	if snapRec.Code != http.StatusNotFound {
		t.Fatalf("unscoped broker GET /apps/snapshots/{digest} = %d (%s), want 404", snapRec.Code, snapRec.Body.String())
	}
	brokerID := api.NewUUID()
	if err := st.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:     brokerID,
		Name:   "broker-1",
		Slug:   "broker-1",
		Status: store.BrokerStatusOnline,
	}); err != nil {
		t.Fatalf("CreateRuntimeBroker: %v", err)
	}
	if err := st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  proj.ID,
		BrokerID:   brokerID,
		BrokerName: "broker-1",
		Status:     store.BrokerStatusOnline,
	}); err != nil {
		t.Fatalf("AddProjectProvider: %v", err)
	}
	brokerReq := req.WithContext(contextWithBrokerIdentity(req.Context(), NewBrokerIdentity(brokerID)))
	snapRec = httptest.NewRecorder()
	srv.handleAppSnapshots(snapRec, brokerReq)
	if snapRec.Code != http.StatusOK {
		t.Fatalf("GET /apps/snapshots/{digest} = %d (%s), want 200", snapRec.Code, snapRec.Body.String())
	}
}

func TestProjectApp_DispatchCapabilityAndReResolve(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	proj := &store.Project{
		ID:      api.NewUUID(),
		Name:    "dispatch-app-proj",
		Slug:    "dispatch-app-proj",
		OwnerID: DevUserID,
	}
	if err := st.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	digest1 := "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	if _, err := st.CreateProjectAppBinding(ctx, &store.ProjectAppBinding{
		ProjectID:  proj.ID,
		SourceKind: store.AppSourceKindSCM,
		SourceURL:  "https://github.com/org/demo",
		Commit:     "aaaa1111",
		Digest:     digest1,
		Name:       "demo-app",
		Version:    "1.0.0",
		MountName:  "demo-app",
		PathOnPATH: true,
		ApplyState: store.AppApplyStateOK,
	}); err != nil {
		t.Fatalf("CreateProjectAppBinding: %v", err)
	}

	ag := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "a1",
		Name:      "a1",
		ProjectID: proj.ID,
		OwnerID:   DevUserID,
		Phase:     "created",
	}
	if err := st.CreateAgent(ctx, ag); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	d := NewHTTPAgentDispatcher(st, false, nil)

	// AC-12: Experiment off -> no app snapshot dispatched and no capability error.
	d.SetApplicationsEnabledProvider(func() bool { return false })
	oldBroker := &store.RuntimeBroker{ID: "b-old", Name: "old-broker", Capabilities: &store.BrokerCapabilities{AppSnapshots: false}}
	if err := d.checkAppBrokerCapability(ctx, proj.ID, oldBroker); err != nil {
		t.Fatalf("experiment off should not gate broker: %v", err)
	}
	if snap, err := d.resolveAppSnapshotForDispatch(ctx, ag); err != nil || snap != nil {
		t.Fatalf("experiment off should return nil snapshot, got (%+v, %v)", snap, err)
	}

	// Experiment on -> old broker lacking AppSnapshots gets 412 app_broker_unsupported.
	d.SetApplicationsEnabledProvider(func() bool { return true })
	capErr := d.checkAppBrokerCapability(ctx, proj.ID, oldBroker)
	if capErr == nil {
		t.Fatal("expected error for broker lacking AppSnapshots capability")
	}
	rec := httptest.NewRecorder()
	if !writeAppDispatchError(rec, capErr) {
		t.Fatalf("writeAppDispatchError did not handle %v", capErr)
	}
	if rec.Code != http.StatusPreconditionFailed || !bytes.Contains(rec.Body.Bytes(), []byte(ErrCodeAppBrokerUnsupported)) {
		t.Fatalf("got %d %s, want 412 %s", rec.Code, rec.Body.String(), ErrCodeAppBrokerUnsupported)
	}

	// Capable broker succeeds and records AppliedConfig.AppDigest on the agent.
	newBroker := &store.RuntimeBroker{ID: "b-new", Name: "new-broker", Capabilities: &store.BrokerCapabilities{AppSnapshots: true}}
	if err := d.checkAppBrokerCapability(ctx, proj.ID, newBroker); err != nil {
		t.Fatalf("capable broker unexpectedly refused: %v", err)
	}
	snap, err := d.resolveAppSnapshotForDispatch(ctx, ag)
	if err != nil || snap == nil {
		t.Fatalf("resolveAppSnapshotForDispatch = (%+v, %v)", snap, err)
	}
	if snap.Digest != digest1 || snap.MountName != "demo-app" || !snap.PathOnPATH {
		t.Fatalf("unexpected AppSnapshotMount: %+v", snap)
	}
	gotAgent, err := st.GetAgent(ctx, ag.ID)
	if err != nil {
		t.Fatalf("GetAgent: %v", err)
	}
	if gotAgent.AppliedConfig == nil || gotAgent.AppliedConfig.AppDigest != digest1 {
		t.Fatalf("AppliedConfig.AppDigest = %+v, want %s", gotAgent.AppliedConfig, digest1)
	}
	_ = srv
}

func TestProjectApp_AuthzBeforeAppManaged(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	enableAppsExperiments(t, srv)

	proj := &store.Project{
		ID:      api.NewUUID(),
		Name:    "authz-app-proj",
		Slug:    "authz-app-proj",
		OwnerID: DevUserID,
	}
	if err := st.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if _, err := st.CreateProjectAppBinding(ctx, &store.ProjectAppBinding{
		ProjectID:  proj.ID,
		SourceKind: store.AppSourceKindSCM,
		SourceURL:  "https://github.com/org/demo",
		Commit:     "deadbeef",
		Digest:     "sha256:2222222222222222222222222222222222222222222222222222222222222222",
		Name:       "demo-app",
		MountName:  "demo-app",
		PathOnPATH: true,
		ApplyState: store.AppApplyStateOK,
	}); err != nil {
		t.Fatalf("CreateProjectAppBinding: %v", err)
	}

	appTmpl := &store.Template{
		ID:          api.NewUUID(),
		Name:        "app-worker",
		Slug:        "app-worker",
		Harness:     "claude",
		Scope:       store.TemplateScopeProject,
		ScopeID:     proj.ID,
		ProjectID:   proj.ID,
		Status:      store.TemplateStatusActive,
		Layout:      store.TemplateLayoutBlobs,
		StoragePath: "templates/projects/" + proj.ID + "/app-worker",
		ManagedBy:   store.ManagedByApp,
		CreatedBy:   DevUserID,
	}
	if err := st.CreateTemplate(ctx, appTmpl); err != nil {
		t.Fatalf("CreateTemplate: %v", err)
	}

	// Create a non-member user with no project roles.
	outsider := &store.User{
		ID:          api.NewUUID(),
		Email:       "outsider@example.com",
		DisplayName: "Outsider",
		Role:        "member",
		Status:      "active",
	}
	if err := st.CreateUser(ctx, outsider); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	outsiderToken, _, _, err := srv.userTokenService.GenerateTokenPair(outsider.ID, outsider.Email, outsider.DisplayName, outsider.Role, ClientTypeAPI)
	if err != nil {
		t.Fatalf("GenerateTokenPair: %v", err)
	}

	// Create an agent token for a different project (no permission on proj).
	agentToken := mintRecordedAgentToken(t, srv, st, []AgentTokenScope{ScopeAgentStatusUpdate})

	cases := []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{"PUT template", http.MethodPut, "/api/v1/templates/" + appTmpl.ID, map[string]any{"name": "app-worker"}},
		{"PATCH template", http.MethodPatch, "/api/v1/templates/" + appTmpl.ID, map[string]any{"description": "edited"}},
		{"DELETE template", http.MethodDelete, "/api/v1/templates/" + appTmpl.ID, nil},
		{"POST upload", http.MethodPost, "/api/v1/templates/" + appTmpl.ID + "/upload", map[string]any{"files": []any{}}},
		{"POST finalize", http.MethodPost, "/api/v1/templates/" + appTmpl.ID + "/finalize", map[string]any{}},
		{"POST reimport", http.MethodPost, "/api/v1/templates/" + appTmpl.ID + "/reimport", nil},
		{"PUT file", http.MethodPut, "/api/v1/templates/" + appTmpl.ID + "/files/scion-agent.yaml", map[string]any{"content": "default_harness_config: claude\n"}},
		{"DELETE file", http.MethodDelete, "/api/v1/templates/" + appTmpl.ID + "/files/scion-agent.yaml", nil},
		{"POST set-template", http.MethodPost, "/api/v1/projects/" + proj.ID + "/set-template", map[string]any{"isTemplate": true}},
	}

	sendAs := func(token, method, path string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rdr = bytes.NewReader(raw)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rdr)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	for _, tc := range cases {
		t.Run("outsider/"+tc.name, func(t *testing.T) {
			rec := sendAs(outsiderToken, tc.method, tc.path, tc.body)
			if rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
				t.Fatalf("outsider %s %s = %d (%s), want 403 or 404 (must not leak 409 app_managed)", tc.method, tc.path, rec.Code, rec.Body.String())
			}
		})
		t.Run("agent/"+tc.name, func(t *testing.T) {
			rec := sendAs(agentToken, tc.method, tc.path, tc.body)
			if rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
				t.Fatalf("agent %s %s = %d (%s), want 403 or 404 (must not leak 409 app_managed)", tc.method, tc.path, rec.Code, rec.Body.String())
			}
		})
		t.Run("owner/"+tc.name, func(t *testing.T) {
			rec := doRequest(t, srv, tc.method, tc.path, tc.body)
			if rec.Code != http.StatusConflict || !bytes.Contains(rec.Body.Bytes(), []byte(ErrCodeAppManaged)) {
				t.Fatalf("owner %s %s = %d (%s), want 409 %s", tc.method, tc.path, rec.Code, rec.Body.String(), ErrCodeAppManaged)
			}
		})
	}
}

func TestProjectApp_RenamedTemplateRecordsAppSlug(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	srv.SetStorage(stor)
	enableAppsExperiments(t, srv)

	srcDir := t.TempDir()
	mustWrite := func(rel, content string, mode os.FileMode) {
		t.Helper()
		full := filepath.Join(srcDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("scion-project.yaml", `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: rename-app
  version: 0.1.0
application:
  mountName: rename-app
templates:
  - slug: worker
    path: templates/worker
`, 0o644)
	mustWrite("templates/worker/scion-agent.yaml", "default_harness_config: claude\n", 0o644)

	bundle, idx, err := projectbundle.ReadSourceDir(srcDir, projectbundle.DefaultSourceLimits())
	if err != nil {
		t.Fatalf("ReadSourceDir: %v", err)
	}
	defer func() { _ = bundle.Close() }()

	req := projecttransfer.ImportRequest{
		Slug:        "rename-app-proj",
		Application: &projecttransfer.ApplicationImportOptions{Bind: true},
		Resolutions: map[string]string{"template/worker": "rename:custom-worker"},
	}
	plan, err := projecttransfer.Plan(bundle, req, srv.buildImportTargetFacts(ctx))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(plan.Templates) != 1 || plan.Templates[0].Entry.Slug != "custom-worker" || plan.Templates[0].OriginalSlug != "worker" {
		t.Fatalf("unexpected planned template: %+v", plan.Templates)
	}

	snapRes, err := srv.appBindingService().PlanSnapshot(bundle, idx)
	if err != nil {
		t.Fatalf("PlanSnapshot: %v", err)
	}
	if err := srv.appBindingService().PersistSnapshot(ctx, bundle, snapRes, "https://github.com/org/rename-app", "cafebabe"); err != nil {
		t.Fatalf("PersistSnapshot: %v", err)
	}

	rec := httptest.NewRecorder()
	srv.executeProjectImport(ctx, rec, DevUserID, bundle, plan, req, nil, "https://github.com/org/rename-app@cafebabe", "cafebabe", &appInstallOptions{
		ManagedBy:    store.ManagedByApp,
		Snapshot:     snapRes,
		SourceURL:    "https://github.com/org/rename-app",
		SourceCommit: "cafebabe",
		MountName:    "rename-app",
		PathOnPATH:   true,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("executeProjectImport = %d (%s), want 201", rec.Code, rec.Body.String())
	}
	var resp ProjectImportResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	tmpl, err := st.GetTemplateBySlug(ctx, "custom-worker", store.TemplateScopeProject, resp.Project.ID)
	if err != nil {
		t.Fatalf("GetTemplateBySlug: %v", err)
	}
	if tmpl.Slug != "custom-worker" || tmpl.AppSlug != "worker" || tmpl.ManagedBy != store.ManagedByApp {
		t.Fatalf("template Slug=%q AppSlug=%q ManagedBy=%q, want custom-worker/worker/app", tmpl.Slug, tmpl.AppSlug, tmpl.ManagedBy)
	}
}

func TestProjectApp_ImportEndpointE2E(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv, st := testServer(t)
	ctx := context.Background()
	storDir := t.TempDir()
	stor, err := storage.NewLocal(storage.Config{LocalPath: storDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	srv.SetStorage(stor)

	// countStored reports how many objects exist in Hub storage.
	countStored := func() int {
		t.Helper()
		n := 0
		if err := filepath.WalkDir(storDir, func(_ string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() {
				n++
			}
			return nil
		}); err != nil {
			t.Fatalf("walk storage: %v", err)
		}
		return n
	}

	const commitSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const appSourceURL = "https://github.com/acme/apps/tree/v0.1.0/hello-app"
	const templatesSourceURL = appSourceURL + "/templates"

	appFiles := map[string][]byte{
		"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: hello-app
  version: 0.1.0
application:
  mountName: hello-app
templates:
  - slug: app-worker
    path: templates/app-worker
`),
		"templates/app-worker/scion-agent.yaml": []byte("default_harness_config: claude\n"),
		"bin/hello":                             []byte("#!/bin/sh\necho hello\n"),
	}
	collidingFiles := map[string][]byte{
		"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: collide-app
  version: 0.1.0
application:
  mountName: shared-data
project:
  sharedDirs:
    - name: shared-data
`),
	}

	fakeGH := &fakeRemoteBundleGitHub{
		refs: map[string]string{"refs/tags/v0.1.0": commitSHA},
		filesByPath: map[string]map[string][]byte{
			"hello-app":   appFiles,
			"collide-app": collidingFiles,
			// No manifest sharedDirs: the Hub default scratchpad dir applies.
			"scratchpad-app": {"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: scratchpad
  version: 0.1.0
application:
  mountName: scratchpad
`)},
			// The app's template folder, importable as plain templates.
			"hello-app/templates": {"app-worker/scion-agent.yaml": []byte("default_harness_config: claude\n")},
		},
	}
	srv.templateGitHubClient = fakeGH.client(t)

	// 1. project.template_bundles on, project.applications off -> 404.
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.ProjectTemplateBundles: true,
		experiments.ProjectApplications:    false,
	})
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun:      true,
		SourceURL:   appSourceURL,
		Application: &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("experiment off POST /projects/import = %d (%s), want 404", rec.Code, rec.Body.String())
	}

	// Enable both experiments (overrides set above take precedence over defaults).
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.ProjectTemplateBundles: true,
		experiments.ProjectApplications:    true,
	})

	// 2. Agent identity -> 403.
	agentToken := mintRecordedAgentToken(t, srv, st, []AgentTokenScope{ScopeAgentCreate})
	agentBody, _ := json.Marshal(projecttransfer.ImportRequest{
		DryRun:      true,
		SourceURL:   appSourceURL,
		Application: &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	agentReq := httptest.NewRequest(http.MethodPost, "/api/v1/projects/import", bytes.NewReader(agentBody))
	agentReq.Header.Set("Content-Type", "application/json")
	agentReq.Header.Set("Authorization", "Bearer "+agentToken)
	agentRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(agentRec, agentReq)
	if agentRec.Code != http.StatusForbidden {
		t.Fatalf("agent POST /projects/import = %d (%s), want 403", agentRec.Code, agentRec.Body.String())
	}

	// 3. Multipart .tgz with application.bind -> 422 app_source_unpinnable.
	var tgzBuf bytes.Buffer
	_, err = projectbundle.Write(&tgzBuf, &projectbundle.Manifest{
		APIVersion: projectbundle.APIVersionV1Alpha1,
		Kind:       projectbundle.KindProjectTemplateBundle,
		Metadata:   projectbundle.Metadata{Name: "up-app", Version: "0.1.0"},
	}, nil, projectbundle.WorkstationLimits())
	if err != nil {
		t.Fatalf("projectbundle.Write: %v", err)
	}
	var mpBody bytes.Buffer
	mw := multipart.NewWriter(&mpBody)
	reqPart, _ := mw.CreateFormField("request")
	_ = json.NewEncoder(reqPart).Encode(projecttransfer.ImportRequest{
		DryRun:      true,
		Application: &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	bundlePart, _ := mw.CreateFormFile("bundle", "app.scion-project.tgz")
	_, _ = bundlePart.Write(tgzBuf.Bytes())
	_ = mw.Close()
	mpReq := httptest.NewRequest(http.MethodPost, "/api/v1/projects/import", &mpBody)
	mpReq.Header.Set("Content-Type", mw.FormDataContentType())
	mpReq.Header.Set("Authorization", "Bearer "+testDevToken)
	mpRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(mpRec, mpReq)
	if mpRec.Code != http.StatusUnprocessableEntity || !bytes.Contains(mpRec.Body.Bytes(), []byte(ErrCodeAppSourceUnpinnable)) {
		t.Fatalf("multipart bind = %d (%s), want 422 %s", mpRec.Code, mpRec.Body.String(), ErrCodeAppSourceUnpinnable)
	}

	// 4. Colliding sharedDirs / mountName -> 409 app_mount_name_conflict.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun:      true,
		SourceURL:   "https://github.com/acme/apps/tree/v0.1.0/collide-app",
		Application: &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	if rec.Code != http.StatusConflict || !bytes.Contains(rec.Body.Bytes(), []byte(ErrCodeAppMountNameConflict)) {
		t.Fatalf("colliding sharedDir dry-run = %d (%s), want 409 %s", rec.Code, rec.Body.String(), ErrCodeAppMountNameConflict)
	}

	// 4b. A mountName colliding with the Hub default shared dir (the manifest
	// declares none) is refused for preview and apply, leaving nothing behind.
	projectsBefore, err := st.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{Limit: 1000})
	if err != nil {
		t.Fatalf("ListProjects: %v", err)
	}
	for _, dry := range []bool{true, false} {
		rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
			DryRun:                       dry,
			SourceURL:                    "https://github.com/acme/apps/tree/v0.1.0/scratchpad-app",
			Slug:                         "scratchpad-installed",
			ExpectedDigest:               "sha256:unused",
			ExpectedSourceCommit:         commitSHA,
			AcknowledgeExecutableContent: true,
			Application:                  &projecttransfer.ApplicationImportOptions{Bind: true},
		})
		if rec.Code != http.StatusConflict || !bytes.Contains(rec.Body.Bytes(), []byte(ErrCodeAppMountNameConflict)) {
			t.Fatalf("default scratchpad collision (dryRun=%v) = %d (%s), want 409 %s", dry, rec.Code, rec.Body.String(), ErrCodeAppMountNameConflict)
		}
	}
	projectsAfter, err := st.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{Limit: 1000})
	if err != nil {
		t.Fatalf("ListProjects: %v", err)
	}
	if len(projectsAfter.Items) != len(projectsBefore.Items) {
		t.Fatalf("refused import left projects behind: %d -> %d", len(projectsBefore.Items), len(projectsAfter.Items))
	}
	if n := countStored(); n != 0 {
		t.Fatalf("refused import stored %d objects, want 0", n)
	}

	// 5. Dry-run returns snapshotDigest, sourceCommit, and application:executables ack.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun:      true,
		SourceURL:   appSourceURL,
		Application: &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("dry-run POST /projects/import = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var plan projecttransfer.ImportPlan
	if err := json.Unmarshal(rec.Body.Bytes(), &plan); err != nil {
		t.Fatalf("decode plan: %v", err)
	}
	if plan.SnapshotDigest == "" || plan.SourceCommit != commitSHA {
		t.Fatalf("unexpected plan digest/commit: snapshotDigest=%q sourceCommit=%q", plan.SnapshotDigest, plan.SourceCommit)
	}
	// A preview must not write blobs, manifests or app_snapshots rows.
	if n := countStored(); n != 0 {
		t.Fatalf("dry-run bind stored %d objects, want 0", n)
	}
	if _, err := st.GetAppSnapshot(ctx, plan.SnapshotDigest); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("dry-run bind app_snapshots lookup err = %v, want ErrNotFound", err)
	}
	hasExecAck := false
	for _, ack := range plan.Acknowledgements {
		if ack.ItemID == "application:executables" {
			hasExecAck = true
		}
	}
	if !hasExecAck {
		t.Fatalf("expected application:executables acknowledgement in plan: %+v", plan.Acknowledgements)
	}

	// Confirm without acknowledgeExecutableContent -> 422.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		SourceURL:            appSourceURL,
		Slug:                 "installed-hello-app",
		ExpectedDigest:       plan.SnapshotDigest,
		ExpectedSourceCommit: commitSHA,
		Application:          &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("missing ack POST /projects/import = %d (%s), want 422", rec.Code, rec.Body.String())
	}
	if n := countStored(); n != 0 {
		t.Fatalf("refused bind stored %d objects, want 0", n)
	}
	if _, err := st.GetAppSnapshot(ctx, plan.SnapshotDigest); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("refused bind app_snapshots lookup err = %v, want ErrNotFound", err)
	}

	// Control: the same source imports into a plain (non-app-managed) project.
	plainProj := &store.Project{ID: api.NewUUID(), Name: "plain-proj", Slug: "plain-proj", OwnerID: DevUserID}
	if err := st.CreateProject(ctx, plainProj); err != nil {
		t.Fatalf("CreateProject plain: %v", err)
	}
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+plainProj.ID+"/import-templates",
		ImportTemplatesRequest{SourceURL: templatesSourceURL})
	if rec.Code != http.StatusOK {
		t.Fatalf("control import-templates = %d (%s), want 200", rec.Code, rec.Body.String())
	}

	// Confirm with acknowledgeExecutableContent -> 201 with appBinding and app-managed template.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		SourceURL:                    appSourceURL,
		Slug:                         "installed-hello-app",
		ExpectedDigest:               plan.SnapshotDigest,
		ExpectedSourceCommit:         commitSHA,
		AcknowledgeExecutableContent: true,
		Application:                  &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("confirmed POST /projects/import = %d (%s), want 201", rec.Code, rec.Body.String())
	}
	var importResp ProjectImportResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &importResp); err != nil {
		t.Fatalf("decode import response: %v", err)
	}
	if importResp.AppBinding == nil || importResp.AppBinding.Digest != plan.SnapshotDigest || importResp.AppBinding.Commit != commitSHA {
		t.Fatalf("unexpected AppBinding: %+v", importResp.AppBinding)
	}
	tmpl, err := st.GetTemplateBySlug(ctx, "app-worker", store.TemplateScopeProject, importResp.Project.ID)
	if err != nil {
		t.Fatalf("GetTemplateBySlug: %v", err)
	}
	if tmpl.ManagedBy != store.ManagedByApp {
		t.Fatalf("imported template ManagedBy = %q, want %q", tmpl.ManagedBy, store.ManagedByApp)
	}
	if _, err := st.GetAppSnapshot(ctx, plan.SnapshotDigest); err != nil {
		t.Fatalf("confirmed bind app_snapshots lookup: %v", err)
	}

	// Resource import and sync must not overwrite an app-managed template.
	appProjectID := importResp.Project.ID
	for _, tc := range []struct {
		name string
		path string
		body any
	}{
		{"import-templates", "/api/v1/projects/" + appProjectID + "/import-templates", ImportTemplatesRequest{SourceURL: templatesSourceURL}},
		{"resources import", "/api/v1/resources/import", ImportResourcesRequest{
			Kind: "template", Scope: "project", ScopeID: appProjectID, SourceURL: templatesSourceURL,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(t, srv, http.MethodPost, tc.path, tc.body)
			if rec.Code != http.StatusConflict || !bytes.Contains(rec.Body.Bytes(), []byte(ErrCodeAppManaged)) {
				t.Fatalf("POST %s = %d (%s), want 409 %s", tc.path, rec.Code, rec.Body.String(), ErrCodeAppManaged)
			}
			after, err := st.GetTemplateBySlug(ctx, "app-worker", store.TemplateScopeProject, appProjectID)
			if err != nil {
				t.Fatalf("GetTemplateBySlug: %v", err)
			}
			if after.ContentHash != tmpl.ContentHash {
				t.Fatalf("ContentHash changed: %q -> %q", tmpl.ContentHash, after.ContentHash)
			}
		})
	}
}
