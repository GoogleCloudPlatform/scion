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
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projecttransfer"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestProjectApp_DriftLatestOnGet_P84(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv, _ := testServer(t)
	stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	srv.SetStorage(stor)
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.ProjectTemplateBundles: true,
		experiments.ProjectApplications:    true,
	})

	const (
		commitV1 = "1111111111111111111111111111111111111111"
		commitV2 = "2222222222222222222222222222222222222222"
	)
	v1Files := map[string][]byte{
		"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: drift-app
  version: 0.1.0
application:
  mountName: drift-app
templates:
  - slug: app-worker
    path: templates/app-worker
`),
		"templates/app-worker/scion-agent.yaml": []byte("default_harness_config: claude\n"),
	}

	fakeGH := &fakeRemoteBundleGitHub{
		refs: map[string]string{
			"refs/heads/main": commitV1,
		},
		filesByPath: map[string]map[string][]byte{
			"drift-app": v1Files,
		},
	}
	srv.templateGitHubClient = fakeGH.client(t)

	now := time.Date(2026, 12, 13, 20, 0, 0, 0, time.UTC)
	srv.appDrift.Now = func() time.Time { return now }

	const srcURL = "https://github.com/acme/apps/tree/main/drift-app"
	dryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun:      true,
		SourceURL:   srcURL,
		Application: &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	if dryRec.Code != http.StatusOK {
		t.Fatalf("dryRun = %d (%s)", dryRec.Code, dryRec.Body.String())
	}
	var dryPlan projecttransfer.ImportPlan
	_ = json.Unmarshal(dryRec.Body.Bytes(), &dryPlan)

	realRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		SourceURL:                    srcURL,
		ExpectedDigest:               dryPlan.SnapshotDigest,
		ExpectedSourceCommit:         dryPlan.SourceCommit,
		AcknowledgeExecutableContent: true,
		Application:                  &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	if realRec.Code != http.StatusCreated {
		t.Fatalf("install = %d (%s)", realRec.Code, realRec.Body.String())
	}
	var inst ProjectImportResponse
	_ = json.Unmarshal(realRec.Body.Bytes(), &inst)

	// Advance remote main to commitV2.
	fakeGH.refs["refs/heads/main"] = commitV2

	// First GET /app resolves commitV2 and caches it for 10 minutes.
	getRec := doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+inst.Project.ID+"/app", nil)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /app = %d (%s)", getRec.Code, getRec.Body.String())
	}
	var appResp ProjectAppResponse
	if err := json.Unmarshal(getRec.Body.Bytes(), &appResp); err != nil {
		t.Fatalf("decode appResp: %v", err)
	}
	if appResp.Latest == nil || appResp.Latest.Commit != commitV2 || !appResp.Latest.CheckedAt.Equal(now) {
		t.Fatalf("Latest = %+v, want commit=%s checkedAt=%v", appResp.Latest, commitV2, now)
	}

	// Within 10m TTL, cached commitV2 is returned even if upstream moves.
	fakeGH.refs["refs/heads/main"] = "3333333333333333333333333333333333333333"
	now = now.Add(5 * time.Minute)
	getRec2 := doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+inst.Project.ID+"/app", nil)
	var appResp2 ProjectAppResponse
	_ = json.Unmarshal(getRec2.Body.Bytes(), &appResp2)
	if appResp2.Latest == nil || appResp2.Latest.Commit != commitV2 {
		t.Fatalf("cached Latest = %+v, want %s", appResp2.Latest, commitV2)
	}
}

func TestProjectApp_ReferenceExportAndImportRoundTrip_P84(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv, st := testServer(t)
	ctx := context.Background()

	stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	srv.SetStorage(stor)
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.ProjectTemplateBundles: true,
		experiments.ProjectApplications:    true,
	})

	const commitV1 = "1111111111111111111111111111111111111111"
	appFiles := map[string][]byte{
		"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: ref-app
  version: 0.1.0
application:
  mountName: ref-app
templates:
  - slug: app-worker
    path: templates/app-worker
envVars:
  - key: APP_VAR
    value: from-app
`),
		"templates/app-worker/scion-agent.yaml": []byte("default_harness_config: claude\n"),
		"bin/hello":                             []byte("#!/bin/sh\necho hello\n"),
	}
	fakeGH := &fakeRemoteBundleGitHub{
		refs: map[string]string{
			"refs/tags/v0.1.0": commitV1,
		},
		filesByPath: map[string]map[string][]byte{
			"ref-app": appFiles,
		},
	}
	srv.templateGitHubClient = fakeGH.client(t)

	const srcURL = "https://github.com/acme/apps/tree/v0.1.0/ref-app"
	dryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun:      true,
		SourceURL:   srcURL,
		Application: &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	if dryRec.Code != http.StatusOK {
		t.Fatalf("dryRun = %d (%s)", dryRec.Code, dryRec.Body.String())
	}
	var dryPlan projecttransfer.ImportPlan
	_ = json.Unmarshal(dryRec.Body.Bytes(), &dryPlan)

	instRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		SourceURL:                    srcURL,
		ExpectedDigest:               dryPlan.SnapshotDigest,
		ExpectedSourceCommit:         dryPlan.SourceCommit,
		AcknowledgeExecutableContent: true,
		Application:                  &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	if instRec.Code != http.StatusCreated {
		t.Fatalf("install = %d (%s)", instRec.Code, instRec.Body.String())
	}
	var inst ProjectImportResponse
	_ = json.Unmarshal(instRec.Body.Bytes(), &inst)
	projID := inst.Project.ID

	// Add user-owned env var + instance-only secret + instance-only gitRemote/label.
	if err := st.CreateEnvVar(ctx, &store.EnvVar{
		ID:      api.NewUUID(),
		Scope:   store.ScopeProject,
		ScopeID: projID,
		Key:     "USER_CUSTOM_VAR",
		Value:   "user-value",
	}); err != nil {
		t.Fatalf("CreateEnvVar: %v", err)
	}
	if err := st.CreateSecret(ctx, &store.Secret{
		ID:             api.NewUUID(),
		Scope:          store.ScopeProject,
		ScopeID:        projID,
		Key:            "INSTANCE_SECRET",
		EncryptedValue: "SUPER_SECRET_LEAK_CHECK",
		SecretType:     store.SecretTypeEnvironment,
	}); err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}
	proj, err := st.GetProject(ctx, projID)
	if err != nil {
		t.Fatalf("GetProject: %v", err)
	}
	proj.GitRemote = "https://github.com/acme/instance-workspace.git"
	if proj.Labels == nil {
		proj.Labels = map[string]string{}
	}
	proj.Labels["custom-instance-label"] = "DO_NOT_EXPORT_LABEL"
	if err := st.UpdateProject(ctx, proj); err != nil {
		t.Fatalf("UpdateProject: %v", err)
	}

	// 1. Default export (appMode omitted -> reference) returns a v1alpha2 reference bundle.
	expRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projID+"/export", ExportProjectRequest{})
	if expRec.Code != http.StatusOK {
		t.Fatalf("reference export = %d (%s)", expRec.Code, expRec.Body.String())
	}
	refArchive := expRec.Body.Bytes()
	refBundle, err := projectbundle.Read(bytes.NewReader(refArchive), projectbundle.Limits{})
	if err != nil {
		t.Fatalf("projectbundle.Read reference archive: %v", err)
	}
	defer func() { _ = refBundle.Close() }()

	if refBundle.Manifest.APIVersion != projectbundle.APIVersionV1Alpha2 {
		t.Fatalf("apiVersion = %q, want v1alpha2", refBundle.Manifest.APIVersion)
	}
	if refBundle.Manifest.Application == nil || refBundle.Manifest.Application.Source == nil {
		t.Fatalf("expected application.source in reference export")
	}
	if refBundle.Manifest.Application.Source.Digest != inst.SnapshotDigest || refBundle.Manifest.Application.Source.Commit != commitV1 {
		t.Fatalf("unexpected application.source: %+v", refBundle.Manifest.Application.Source)
	}
	if len(refBundle.Manifest.Templates) != 0 {
		t.Fatalf("expected app-managed template excluded from reference export, got %+v", refBundle.Manifest.Templates)
	}
	// AC-6 leak check on manifest YAML.
	manifestRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projID+"/export", ExportProjectRequest{ManifestOnly: true})
	if manifestRec.Code != http.StatusOK {
		t.Fatalf("manifest-only reference export = %d (%s)", manifestRec.Code, manifestRec.Body.String())
	}
	yamlStr := manifestRec.Body.String()
	for _, forbidden := range []string{"SUPER_SECRET_LEAK_CHECK", "instance-workspace.git", "DO_NOT_EXPORT_LABEL", "APP_VAR"} {
		if strings.Contains(yamlStr, forbidden) {
			t.Fatalf("AC-6 leak: %q appeared in reference export manifest:\n%s", forbidden, yamlStr)
		}
	}
	if !strings.Contains(yamlStr, "USER_CUSTOM_VAR") {
		t.Fatalf("expected user-owned env var USER_CUSTOM_VAR in reference export:\n%s", yamlStr)
	}

	// 2. Inline export produces v1alpha1 with no application section and includes app rows.
	inlineRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projID+"/export", ExportProjectRequest{
		AppMode: projecttransfer.AppModeInline,
	})
	if inlineRec.Code != http.StatusOK {
		t.Fatalf("inline export = %d (%s)", inlineRec.Code, inlineRec.Body.String())
	}
	inlineBundle, err := projectbundle.Read(bytes.NewReader(inlineRec.Body.Bytes()), projectbundle.Limits{})
	if err != nil {
		t.Fatalf("projectbundle.Read inline archive: %v", err)
	}
	defer func() { _ = inlineBundle.Close() }()
	if inlineBundle.Manifest.APIVersion != projectbundle.APIVersionV1Alpha1 || inlineBundle.Manifest.Application != nil {
		t.Fatalf("inline export = (%q, app=%v), want v1alpha1 with nil application", inlineBundle.Manifest.APIVersion, inlineBundle.Manifest.Application)
	}
	if len(inlineBundle.Manifest.Templates) != 1 || inlineBundle.Manifest.Templates[0].Slug != "app-worker" {
		t.Fatalf("inline export templates = %+v, want app-worker", inlineBundle.Manifest.Templates)
	}

	// 3. Importing the reference bundle installs the app AND the user-owned overlay rows.
	refDryRec := doMultipartImport(t, srv, projecttransfer.ImportRequest{
		Name:   "imported-from-ref",
		DryRun: true,
	}, refArchive, "")
	if refDryRec.Code != http.StatusOK {
		t.Fatalf("reference import dryRun = %d (%s)", refDryRec.Code, refDryRec.Body.String())
	}
	var refImportPlan projecttransfer.ImportPlan
	if err := json.Unmarshal(refDryRec.Body.Bytes(), &refImportPlan); err != nil {
		t.Fatalf("decode refImportPlan: %v", err)
	}
	if refImportPlan.SnapshotDigest != inst.SnapshotDigest || refImportPlan.SourceCommit != commitV1 {
		t.Fatalf("unexpected refImportPlan: digest=%s commit=%s", refImportPlan.SnapshotDigest, refImportPlan.SourceCommit)
	}

	refConfirmRec := doMultipartImport(t, srv, projecttransfer.ImportRequest{
		Name:                         "imported-from-ref",
		ExpectedDigest:               refImportPlan.Digest,
		ExpectedSourceCommit:         refImportPlan.SourceCommit,
		AcknowledgeExecutableContent: true,
	}, refArchive, "")
	if refConfirmRec.Code != http.StatusCreated {
		t.Fatalf("reference import confirm = %d (%s)", refConfirmRec.Code, refConfirmRec.Body.String())
	}
	var refImportResp ProjectImportResponse
	if err := json.Unmarshal(refConfirmRec.Body.Bytes(), &refImportResp); err != nil {
		t.Fatalf("decode refImportResp: %v", err)
	}
	if refImportResp.AppBinding == nil || refImportResp.AppBinding.Digest != inst.SnapshotDigest {
		t.Fatalf("expected bound app on imported project, got %+v", refImportResp.AppBinding)
	}

	// Verify app template has managed_by="app" and user env var has managed_by="".
	newProjID := refImportResp.Project.ID
	tmpls, err := st.ListTemplates(ctx, store.TemplateFilter{Scope: store.TemplateScopeProject, ScopeID: newProjID}, store.ListOptions{Limit: 50})
	if err != nil {
		t.Fatalf("ListTemplates: %v", err)
	}
	if len(tmpls.Items) != 1 || tmpls.Items[0].Slug != "app-worker" || tmpls.Items[0].ManagedBy != store.ManagedByApp {
		t.Fatalf("imported templates = %+v, want app-worker with managed_by=app", tmpls.Items)
	}
	envs, err := st.ListEnvVars(ctx, store.EnvVarFilter{Scope: store.ScopeProject, ScopeID: newProjID})
	if err != nil {
		t.Fatalf("ListEnvVars: %v", err)
	}
	var sawAppEnv, sawUserEnv bool
	for _, ev := range envs {
		if ev.Key == "APP_VAR" && ev.ManagedBy == store.ManagedByApp {
			sawAppEnv = true
		}
		if ev.Key == "USER_CUSTOM_VAR" && ev.ManagedBy == "" && ev.Value == "user-value" {
			sawUserEnv = true
		}
	}
	if !sawAppEnv || !sawUserEnv {
		t.Fatalf("imported env vars = %+v, want APP_VAR(app) and USER_CUSTOM_VAR(user)", envs)
	}

	// 4. Upload binding refuses reference export (default & explicit) with 422, allows inline.
	uploadProj := &store.Project{ID: api.NewUUID(), Name: "upload-app-proj", Slug: "upload-app-proj", OwnerID: DevUserID}
	if err := st.CreateProject(ctx, uploadProj); err != nil {
		t.Fatalf("CreateProject uploadProj: %v", err)
	}
	if _, err := st.CreateProjectAppBinding(ctx, &store.ProjectAppBinding{
		ProjectID:  uploadProj.ID,
		SourceKind: store.AppSourceKindUpload,
		Digest:     inst.SnapshotDigest,
		Name:       "uploaded-app",
		MountName:  "uploaded-app",
		ApplyState: store.AppApplyStateOK,
	}); err != nil {
		t.Fatalf("CreateProjectAppBinding upload: %v", err)
	}
	refusedRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+uploadProj.ID+"/export", ExportProjectRequest{})
	if refusedRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("upload binding default export = %d (%s), want 422", refusedRec.Code, refusedRec.Body.String())
	}
	allowedInlineRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+uploadProj.ID+"/export", ExportProjectRequest{
		AppMode: projecttransfer.AppModeInline,
	})
	if allowedInlineRec.Code != http.StatusOK {
		t.Fatalf("upload binding inline export = %d (%s), want 200", allowedInlineRec.Code, allowedInlineRec.Body.String())
	}
}

func TestProjectApp_ReferenceImportIntegrityMismatch_P84(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv, st := testServer(t)
	ctx := context.Background()

	stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	srv.SetStorage(stor)
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.ProjectTemplateBundles: true,
		experiments.ProjectApplications:    true,
	})

	const (
		commitV1       = "1111111111111111111111111111111111111111"
		tamperedCommit = "999999999999" // non-40-char ref resolved by fakeGH to commitV1
		tamperedDigest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
		srcURL         = "https://github.com/acme/apps/tree/v0.1.0/ref-app"
	)

	appFiles := map[string][]byte{
		"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: ref-app
  version: 0.1.0
application:
  mountName: ref-app
templates:
  - slug: app-worker
    path: templates/app-worker
`),
		"templates/app-worker/scion-agent.yaml": []byte("default_harness_config: claude\n"),
	}
	fakeGH := &fakeRemoteBundleGitHub{
		refs: map[string]string{
			"refs/tags/v0.1.0": commitV1,
			commitV1:           commitV1,
			tamperedCommit:     commitV1, // remote resolves to commitV1 instead of tamperedCommit
		},
		filesByPath: map[string]map[string][]byte{
			"ref-app": appFiles,
		},
	}
	srv.templateGitHubClient = fakeGH.client(t)

	// Compute the real snapshot digest via a dry-run install so we can tamper
	// with only one field at a time in each subtest.
	dryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun:      true,
		SourceURL:   srcURL,
		Application: &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	if dryRec.Code != http.StatusOK {
		t.Fatalf("dryRun install = %d (%s)", dryRec.Code, dryRec.Body.String())
	}
	var dryPlan projecttransfer.ImportPlan
	if err := json.Unmarshal(dryRec.Body.Bytes(), &dryPlan); err != nil {
		t.Fatalf("decode dryPlan: %v", err)
	}
	realDigest := dryPlan.SnapshotDigest

	buildRefBundle := func(t *testing.T, commit, digest string) ([]byte, string) {
		t.Helper()
		m := &projectbundle.Manifest{
			APIVersion: projectbundle.APIVersionV1Alpha2,
			Kind:       projectbundle.KindProjectTemplateBundle,
			Metadata:   projectbundle.Metadata{Name: "tampered-ref", Version: "0.1.0"},
			Application: &projectbundle.Application{
				MountName: "ref-app",
				Source: &projectbundle.ApplicationSource{
					URL:    srcURL,
					Ref:    "v0.1.0",
					Commit: commit,
					Digest: digest,
				},
			},
		}
		var buf bytes.Buffer
		bundleDigest, err := projectbundle.Write(&buf, m, nil, projectbundle.Limits{})
		if err != nil {
			t.Fatalf("projectbundle.Write: %v", err)
		}
		return buf.Bytes(), bundleDigest
	}

	assertNoProjectOrBindingCreated := func(t *testing.T, beforeCount int, slug string) {
		t.Helper()
		projs, err := st.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{Limit: 100})
		if err != nil {
			t.Fatalf("ListProjects: %v", err)
		}
		if len(projs.Items) != beforeCount {
			t.Fatalf("project count = %d, want %d (no project row should be created)", len(projs.Items), beforeCount)
		}
		for _, p := range projs.Items {
			if p.Slug == slug {
				t.Fatalf("unexpected project %q created after integrity mismatch", slug)
			}
		}
	}

	cases := []struct {
		name           string
		slug           string
		manifestCommit string
		manifestDigest string
		reqCommit      string
		wantMsgSubstr  string
	}{
		{
			name:           "tampered snapshot digest returns 409 integrity_mismatch",
			slug:           "tampered-digest-proj",
			manifestCommit: commitV1,
			manifestDigest: tamperedDigest,
			reqCommit:      commitV1,
			wantMsgSubstr:  "application.source.digest",
		},
		{
			name:           "tampered source commit returns 409 integrity_mismatch",
			slug:           "tampered-commit-proj",
			manifestCommit: tamperedCommit,
			manifestDigest: realDigest,
			reqCommit:      commitV1,
			wantMsgSubstr:  "application.source.commit",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			beforeProjs, err := st.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{Limit: 100})
			if err != nil {
				t.Fatalf("ListProjects before: %v", err)
			}
			beforeCount := len(beforeProjs.Items)

			archiveBytes, bundleDigest := buildRefBundle(t, tc.manifestCommit, tc.manifestDigest)
			rec := doMultipartImport(t, srv, projecttransfer.ImportRequest{
				Name:                         tc.slug,
				Slug:                         tc.slug,
				ExpectedDigest:               bundleDigest,
				ExpectedSourceCommit:         tc.reqCommit,
				AcknowledgeExecutableContent: true,
			}, archiveBytes, "")

			if rec.Code != http.StatusConflict {
				t.Fatalf("status = %d (%s), want 409", rec.Code, rec.Body.String())
			}
			var errResp struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
				t.Fatalf("decode error response: %v (%s)", err, rec.Body.String())
			}
			if errResp.Error.Code != projectbundle.ErrCodeIntegrityMismatch {
				t.Fatalf("error code = %q, want %q (%s)", errResp.Error.Code, projectbundle.ErrCodeIntegrityMismatch, rec.Body.String())
			}
			if !strings.Contains(errResp.Error.Message, tc.wantMsgSubstr) {
				t.Fatalf("error message = %q, want substring %q", errResp.Error.Message, tc.wantMsgSubstr)
			}
			assertNoProjectOrBindingCreated(t, beforeCount, tc.slug)
		})
	}
}
