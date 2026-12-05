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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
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
	mustWrite("templates/app-worker/scion-agent.yaml", "harness: claude\n", 0o644)
	mustWrite("bin/hello", "#!/bin/sh\necho hello\n", 0o755)

	bundle, idx, err := projectbundle.ReadSourceDir(srcDir, projectbundle.DefaultSourceLimits())
	if err != nil {
		t.Fatalf("ReadSourceDir: %v", err)
	}
	defer func() { _ = bundle.Close() }()

	snapRes, err := srv.appBindingService().BuildSnapshot(ctx, bundle, idx, "https://github.com/org/hello-app", "deadbeef")
	if err != nil {
		t.Fatalf("BuildSnapshot: %v", err)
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
		StoragePath: "templates/groves/" + proj.ID + "/app-worker",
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
		{"PUT file", http.MethodPut, "/api/v1/templates/" + appTmpl.ID + "/files/scion-agent.yaml", map[string]any{"content": "harness: claude\n"}},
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

	// Direct call to handleAppSnapshots requires broker identity and returns manifest + blobs.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/apps/snapshots/"+snapRes.Digest, nil)
	snapRec := httptest.NewRecorder()
	srv.handleAppSnapshots(snapRec, req)
	if snapRec.Code != http.StatusForbidden {
		t.Fatalf("unauthenticated GET /apps/snapshots/{digest} = %d, want 403", snapRec.Code)
	}
	brokerReq := req.WithContext(contextWithBrokerIdentity(req.Context(), NewBrokerIdentity("broker-1")))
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
