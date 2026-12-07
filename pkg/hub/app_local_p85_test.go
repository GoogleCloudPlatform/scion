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
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projecttransfer"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func writeLocalAppTree(t *testing.T, dir, version, promptBody string, withBin bool) {
	t.Helper()
	mustWrite := func(rel, content string, mode os.FileMode) {
		t.Helper()
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), mode); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	manifest := "apiVersion: scion.dev/v1alpha2\n" +
		"kind: ProjectTemplateBundle\n" +
		"metadata:\n" +
		"  name: local-app\n" +
		"  version: " + version + "\n" +
		"application:\n" +
		"  mountName: local-app\n" +
		"  path: true\n" +
		"templates:\n" +
		"  - slug: worker\n" +
		"    path: templates/worker\n"
	mustWrite("scion-project.yaml", manifest, 0o644)
	mustWrite("templates/worker/scion-agent.yaml", "default_harness_config: claude\n", 0o644)
	mustWrite("templates/worker/system-prompt.md", promptBody, 0o644)
	mustWrite("files/readme.txt", "hello "+version+"\n", 0o644)
	// .git must be skipped cleanly in source mode.
	mustWrite(".git/HEAD", "ref: refs/heads/main\n", 0o644)
	if withBin {
		mustWrite("bin/hello", "#!/bin/sh\necho hello "+version+"\n", 0o755)
	}
}

func doAppJSONRequest(t *testing.T, srv *Server, method, path string, body any, bearer string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	} else {
		req.Header.Set("Authorization", "Bearer "+testDevToken)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestProjectApp_LocalSyncAndHostedRefusal_P85(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	srv.SetStorage(stor)

	appDir := t.TempDir()
	writeLocalAppTree(t, appDir, "0.1.0", "prompt v1\n", false)

	// 1. AC-12: Experiment off -> 404 on local install and sync.
	srv.workstation = true
	rec := doAppJSONRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun:    true,
		SourceURL: appDir,
		Application: &projecttransfer.ApplicationImportOptions{
			Bind:       true,
			SourceKind: store.AppSourceKindLocal,
		},
	}, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("experiment off local import: got %d, want 404 (%s)", rec.Code, rec.Body.String())
	}

	// Enable both experiments.
	enableAppsExperiments(t, srv)

	// 2. AC-7: Hosted Hub (!s.workstation) refuses source_kind=local install
	// (both explicit sourceKind=local and implicit local absolute path).
	srv.workstation = false
	for _, tc := range []struct {
		name string
		kind string
	}{
		{"explicit local", store.AppSourceKindLocal},
		{"implicit local path", ""},
	} {
		t.Run("hosted_refuses_install_"+tc.name, func(t *testing.T) {
			rec := doAppJSONRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
				DryRun:    true,
				SourceURL: appDir,
				Application: &projecttransfer.ApplicationImportOptions{
					Bind:       true,
					SourceKind: tc.kind,
				},
			}, "")
			if rec.Code != http.StatusForbidden {
				t.Fatalf("hosted local import (%s): got %d, want 403 (%s)", tc.name, rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), ErrCodeAppLocalSourceRefused) {
				t.Fatalf("expected error code %q, got %s", ErrCodeAppLocalSourceRefused, rec.Body.String())
			}
		})
	}

	// 3. Workstation Hub: dry-run + real install with source_kind=local.
	srv.workstation = true
	dryRec := doAppJSONRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun:    true,
		SourceURL: appDir,
		Name:      "Local App Demo",
		Slug:      "local-app-demo",
		Application: &projecttransfer.ApplicationImportOptions{
			Bind:       true,
			SourceKind: store.AppSourceKindLocal,
		},
	}, "")
	if dryRec.Code != http.StatusOK {
		t.Fatalf("workstation local dry-run: got %d, want 200 (%s)", dryRec.Code, dryRec.Body.String())
	}
	var dryPlan projecttransfer.ImportPlan
	if err := json.Unmarshal(dryRec.Body.Bytes(), &dryPlan); err != nil {
		t.Fatalf("decode dry-run plan: %v", err)
	}
	if dryPlan.SnapshotDigest == "" {
		t.Fatalf("expected non-empty snapshotDigest in dry-run plan")
	}
	if dryPlan.SourceCommit != "" {
		t.Fatalf("expected empty sourceCommit for local binding, got %q", dryPlan.SourceCommit)
	}
	// Verify local directory was NOT deleted by dry-run defer cleanup.
	if _, err := os.Stat(filepath.Join(appDir, "scion-project.yaml")); err != nil {
		t.Fatalf("local source directory was modified/deleted after dry-run: %v", err)
	}

	installRec := doAppJSONRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun:                       false,
		SourceURL:                    appDir,
		Name:                         "Local App Demo",
		Slug:                         "local-app-demo",
		ExpectedDigest:               dryPlan.SnapshotDigest,
		AcknowledgeExecutableContent: true,
		Application: &projecttransfer.ApplicationImportOptions{
			Bind:       true,
			SourceKind: store.AppSourceKindLocal,
		},
	}, "")
	if installRec.Code != http.StatusCreated {
		t.Fatalf("workstation local install: got %d, want 201 (%s)", installRec.Code, installRec.Body.String())
	}
	var installResp ProjectImportResponse
	if err := json.Unmarshal(installRec.Body.Bytes(), &installResp); err != nil {
		t.Fatalf("decode install response: %v", err)
	}
	if installResp.Project == nil || installResp.AppBinding == nil {
		t.Fatalf("expected project and appBinding in install response: %+v", installResp)
	}
	projectID := installResp.Project.ID
	if installResp.AppBinding.SourceKind != store.AppSourceKindLocal {
		t.Fatalf("got sourceKind=%q, want %q", installResp.AppBinding.SourceKind, store.AppSourceKindLocal)
	}
	if installResp.AppBinding.SourceURL != appDir {
		t.Fatalf("got sourceUrl=%q, want %q", installResp.AppBinding.SourceURL, appDir)
	}
	if installResp.AppBinding.Digest != dryPlan.SnapshotDigest {
		t.Fatalf("got digest=%q, want %q", installResp.AppBinding.Digest, dryPlan.SnapshotDigest)
	}
	// Verify local directory still exists after real install.
	if _, err := os.Stat(filepath.Join(appDir, "scion-project.yaml")); err != nil {
		t.Fatalf("local source directory was modified/deleted after install: %v", err)
	}

	// Verify snapshot was persisted as immutable content-addressed object.
	snap1, err := st.GetAppSnapshot(ctx, installResp.AppBinding.Digest)
	if err != nil || snap1 == nil {
		t.Fatalf("expected app_snapshots row for %s: %v", installResp.AppBinding.Digest, err)
	}

	// 4. AC-7: Agent identities get 403 on local import and sync.
	agentTok := mintRecordedAgentToken(t, srv, st, []AgentTokenScope{ScopeAgentStatusUpdate})
	agentSyncRec := doAppJSONRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/sync", ProjectAppSyncRequest{
		DryRun: true,
	}, agentTok)
	if agentSyncRec.Code != http.StatusForbidden {
		t.Fatalf("agent sync: got %d, want 403 (%s)", agentSyncRec.Code, agentSyncRec.Body.String())
	}
	agentImportRec := doAppJSONRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun:    true,
		SourceURL: appDir,
		Application: &projecttransfer.ApplicationImportOptions{
			Bind:       true,
			SourceKind: store.AppSourceKindLocal,
		},
	}, agentTok)
	if agentImportRec.Code != http.StatusForbidden {
		t.Fatalf("agent local import: got %d, want 403 (%s)", agentImportRec.Code, agentImportRec.Body.String())
	}

	// 5. AC-7: Hosted Hub refuses /app/sync and /app/upgrade on a source_kind=local binding.
	srv.workstation = false
	hostedSyncRec := doAppJSONRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/sync", ProjectAppSyncRequest{
		DryRun: true,
	}, "")
	if hostedSyncRec.Code != http.StatusForbidden || !strings.Contains(hostedSyncRec.Body.String(), ErrCodeAppLocalSourceRefused) {
		t.Fatalf("hosted sync: got %d (%s), want 403 %s", hostedSyncRec.Code, hostedSyncRec.Body.String(), ErrCodeAppLocalSourceRefused)
	}
	hostedUpgRec := doAppJSONRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
		DryRun: true,
	}, "")
	if hostedUpgRec.Code != http.StatusForbidden || !strings.Contains(hostedUpgRec.Body.String(), ErrCodeAppLocalSourceRefused) {
		t.Fatalf("hosted upgrade on local binding: got %d (%s), want 403 %s", hostedUpgRec.Code, hostedUpgRec.Body.String(), ErrCodeAppLocalSourceRefused)
	}

	// 6. Workstation Hub: /app/upgrade on local binding directs to /app/sync (422).
	srv.workstation = true
	wsUpgRec := doAppJSONRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
		DryRun: true,
	}, "")
	if wsUpgRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("workstation upgrade on local binding: got %d, want 422 (%s)", wsUpgRec.Code, wsUpgRec.Body.String())
	}

	// 7. Unchanged sync: returns unchanged=true and does not bump revision.
	unchangedRec := doAppJSONRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/sync", ProjectAppSyncRequest{
		DryRun:           false,
		ExpectedRevision: installResp.AppBinding.Revision,
		ExpectedDigest:   installResp.AppBinding.Digest,
	}, "")
	if unchangedRec.Code != http.StatusOK {
		t.Fatalf("unchanged sync: got %d, want 200 (%s)", unchangedRec.Code, unchangedRec.Body.String())
	}
	var unchangedResp ProjectAppUpgradeResponse
	if err := json.Unmarshal(unchangedRec.Body.Bytes(), &unchangedResp); err != nil {
		t.Fatalf("decode unchanged sync: %v", err)
	}
	if !unchangedResp.Unchanged {
		t.Fatalf("expected unchanged=true when disk has not changed")
	}
	if unchangedResp.Binding == nil || unchangedResp.Binding.Revision != installResp.AppBinding.Revision {
		t.Fatalf("expected revision unchanged (%d), got %+v", installResp.AppBinding.Revision, unchangedResp.Binding)
	}

	// 8. Modify local app on disk: update template and add bin/hello (executable change).
	writeLocalAppTree(t, appDir, "0.2.0", "prompt v2 updated\n", true)

	syncDryRec := doAppJSONRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/sync", ProjectAppSyncRequest{
		DryRun: true,
	}, "")
	if syncDryRec.Code != http.StatusOK {
		t.Fatalf("sync dry-run: got %d, want 200 (%s)", syncDryRec.Code, syncDryRec.Body.String())
	}
	var syncDryResp ProjectAppUpgradeResponse
	if err := json.Unmarshal(syncDryRec.Body.Bytes(), &syncDryResp); err != nil {
		t.Fatalf("decode sync dry-run: %v", err)
	}
	if syncDryResp.Unchanged {
		t.Fatalf("expected unchanged=false after local edit")
	}
	if syncDryResp.SnapshotDigest == installResp.AppBinding.Digest {
		t.Fatalf("expected new snapshot digest after edit, got same %s", syncDryResp.SnapshotDigest)
	}
	if syncDryResp.Plan == nil || len(syncDryResp.Plan.ExecutableChanges) == 0 {
		t.Fatalf("expected executableChanges for added bin/hello, got %+v", syncDryResp.Plan)
	}

	// Missing acknowledgement -> 422.
	unackRec := doAppJSONRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/sync", ProjectAppSyncRequest{
		DryRun:           false,
		ExpectedRevision: installResp.AppBinding.Revision,
		ExpectedDigest:   syncDryResp.SnapshotDigest,
	}, "")
	if unackRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unacknowledged sync: got %d, want 422 (%s)", unackRec.Code, unackRec.Body.String())
	}

	// Digest mismatch -> 409.
	mismatchRec := doAppJSONRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/sync", ProjectAppSyncRequest{
		DryRun:                       false,
		ExpectedRevision:             installResp.AppBinding.Revision,
		ExpectedDigest:               installResp.AppBinding.Digest,
		AcknowledgeExecutableContent: true,
	}, "")
	if mismatchRec.Code != http.StatusConflict {
		t.Fatalf("digest mismatch sync: got %d, want 409 (%s)", mismatchRec.Code, mismatchRec.Body.String())
	}

	// Stale revision -> 409.
	staleRevRec := doAppJSONRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/sync", ProjectAppSyncRequest{
		DryRun:                       false,
		ExpectedRevision:             installResp.AppBinding.Revision + 99,
		ExpectedDigest:               syncDryResp.SnapshotDigest,
		AcknowledgeExecutableContent: true,
	}, "")
	if staleRevRec.Code != http.StatusConflict {
		t.Fatalf("stale revision sync: got %d, want 409 (%s)", staleRevRec.Code, staleRevRec.Body.String())
	}

	// Real sync with expectedRevision, expectedDigest, and acknowledgement -> 200.
	applyRec := doAppJSONRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/sync", ProjectAppSyncRequest{
		DryRun:                       false,
		ExpectedRevision:             installResp.AppBinding.Revision,
		ExpectedDigest:               syncDryResp.SnapshotDigest,
		AcknowledgeExecutableContent: true,
	}, "")
	if applyRec.Code != http.StatusOK {
		t.Fatalf("apply sync: got %d, want 200 (%s)", applyRec.Code, applyRec.Body.String())
	}
	var applyResp ProjectAppUpgradeResponse
	if err := json.Unmarshal(applyRec.Body.Bytes(), &applyResp); err != nil {
		t.Fatalf("decode apply sync: %v", err)
	}
	if applyResp.Binding == nil {
		t.Fatalf("expected binding in apply sync response")
	}
	if applyResp.Binding.Digest != syncDryResp.SnapshotDigest {
		t.Fatalf("got digest=%q, want %q", applyResp.Binding.Digest, syncDryResp.SnapshotDigest)
	}
	if applyResp.Binding.Revision <= installResp.AppBinding.Revision {
		t.Fatalf("expected revision to increment: old=%d new=%d", installResp.AppBinding.Revision, applyResp.Binding.Revision)
	}
	if applyResp.Binding.SourceKind != store.AppSourceKindLocal {
		t.Fatalf("expected source_kind to remain local, got %q", applyResp.Binding.SourceKind)
	}
	if len(applyResp.Binding.History) != 1 || applyResp.Binding.History[0].Digest != installResp.AppBinding.Digest {
		t.Fatalf("expected previous digest in binding history, got %+v", applyResp.Binding.History)
	}

	// Verify /app/sync rejects non-local (scm) bindings with 422.
	scmProj := &store.Project{ID: api.NewUUID(), Name: "scm-app", Slug: "scm-app", OwnerID: DevUserID}
	if err := st.CreateProject(ctx, scmProj); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateProjectAppBinding(ctx, &store.ProjectAppBinding{
		ProjectID:  scmProj.ID,
		SourceKind: store.AppSourceKindSCM,
		SourceURL:  "https://github.com/org/app",
		Digest:     snap1.Digest,
		Name:       "scm-app",
		MountName:  "scm-app",
		ApplyState: store.AppApplyStateOK,
	}); err != nil {
		t.Fatal(err)
	}
	scmSyncRec := doAppJSONRequest(t, srv, http.MethodPost, "/api/v1/projects/"+scmProj.ID+"/app/sync", ProjectAppSyncRequest{
		DryRun: true,
	}, "")
	if scmSyncRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("sync on scm binding: got %d, want 422 (%s)", scmSyncRec.Code, scmSyncRec.Body.String())
	}
}

func TestProjectApp_LocalPathContainment_P85(t *testing.T) {
	srv, _ := testServer(t)
	stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	srv.SetStorage(stor)
	enableAppsExperiments(t, srv)
	srv.workstation = true

	// 1. Symlink inside local app tree must be rejected on install.
	symAppDir := t.TempDir()
	writeLocalAppTree(t, symAppDir, "0.1.0", "prompt\n", false)
	outsideFile := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(symAppDir, "files", "escape.txt")); err != nil {
		t.Fatal(err)
	}
	rec := doAppJSONRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun:    true,
		SourceURL: symAppDir,
		Application: &projecttransfer.ApplicationImportOptions{
			Bind:       true,
			SourceKind: store.AppSourceKindLocal,
		},
	}, "")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("symlink inside local app dir: got %d, want 422 (%s)", rec.Code, rec.Body.String())
	}

	// 2. Hardlink inside local app tree must be rejected on install.
	hlAppDir := t.TempDir()
	writeLocalAppTree(t, hlAppDir, "0.1.0", "prompt\n", false)
	if err := os.Link(filepath.Join(hlAppDir, "files", "readme.txt"), filepath.Join(hlAppDir, "files", "hardlink.txt")); err != nil {
		t.Fatal(err)
	}
	rec = doAppJSONRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun:    true,
		SourceURL: hlAppDir,
		Application: &projecttransfer.ApplicationImportOptions{
			Bind:       true,
			SourceKind: store.AppSourceKindLocal,
		},
	}, "")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("hardlink inside local app dir: got %d, want 422 (%s)", rec.Code, rec.Body.String())
	}

	// 3. Symlinked root directory must be rejected.
	realDir := t.TempDir()
	writeLocalAppTree(t, realDir, "0.1.0", "prompt\n", false)
	symRoot := filepath.Join(t.TempDir(), "app-symlink")
	if err := os.Symlink(realDir, symRoot); err != nil {
		t.Fatal(err)
	}
	rec = doAppJSONRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun:    true,
		SourceURL: symRoot,
		Application: &projecttransfer.ApplicationImportOptions{
			Bind:       true,
			SourceKind: store.AppSourceKindLocal,
		},
	}, "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("symlinked root dir: got %d, want 400 (%s)", rec.Code, rec.Body.String())
	}

	// 4. Relative path must be rejected.
	rec = doAppJSONRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun:    true,
		SourceURL: "./relative-app",
		Application: &projecttransfer.ApplicationImportOptions{
			Bind:       true,
			SourceKind: store.AppSourceKindLocal,
		},
	}, "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("relative path: got %d, want 400 (%s)", rec.Code, rec.Body.String())
	}

	// 5. Symlink added AFTER install must be rejected on /app/sync.
	dryRec := doAppJSONRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun:    true,
		SourceURL: realDir,
		Name:      "Sync Containment",
		Slug:      "sync-containment",
		Application: &projecttransfer.ApplicationImportOptions{
			Bind:       true,
			SourceKind: store.AppSourceKindLocal,
		},
	}, "")
	if dryRec.Code != http.StatusOK {
		t.Fatalf("dry-run clean dir: got %d (%s)", dryRec.Code, dryRec.Body.String())
	}
	var plan projecttransfer.ImportPlan
	_ = json.Unmarshal(dryRec.Body.Bytes(), &plan)

	instRec := doAppJSONRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun:                       false,
		SourceURL:                    realDir,
		Name:                         "Sync Containment",
		Slug:                         "sync-containment",
		ExpectedDigest:               plan.SnapshotDigest,
		AcknowledgeExecutableContent: true,
		Application: &projecttransfer.ApplicationImportOptions{
			Bind:       true,
			SourceKind: store.AppSourceKindLocal,
		},
	}, "")
	if instRec.Code != http.StatusCreated {
		t.Fatalf("install clean dir: got %d (%s)", instRec.Code, instRec.Body.String())
	}
	var instResp ProjectImportResponse
	_ = json.Unmarshal(instRec.Body.Bytes(), &instResp)

	if err := os.Symlink(outsideFile, filepath.Join(realDir, "files", "sneaky-link")); err != nil {
		t.Fatal(err)
	}
	syncRec := doAppJSONRequest(t, srv, http.MethodPost, "/api/v1/projects/"+instResp.Project.ID+"/app/sync", ProjectAppSyncRequest{
		DryRun: true,
	}, "")
	if syncRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("sync with symlink escape: got %d, want 422 (%s)", syncRec.Code, syncRec.Body.String())
	}
}
