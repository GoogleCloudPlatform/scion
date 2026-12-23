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
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type attachFaultStore struct {
	store.Store
	fault               *storeFaultSwitch
	failOnCreate        bool
	failOnHookCreate    bool
	failOnProjectUpdate bool
	failOnProvSet       bool
}

func (f *attachFaultStore) CreateSkill(ctx context.Context, skill *store.Skill) error {
	if f.fault.Active() && f.failOnCreate {
		return errors.New("injected skill create failure")
	}
	return f.Store.CreateSkill(ctx, skill)
}

func (f *attachFaultStore) CreateProjectPreStartHook(ctx context.Context, hook *store.ProjectPreStartHook) (*store.ProjectPreStartHook, error) {
	if f.fault.Active() && f.failOnHookCreate {
		return nil, errors.New("injected pre-start hook create failure")
	}
	return f.Store.CreateProjectPreStartHook(ctx, hook)
}

func (f *attachFaultStore) UpdateProject(ctx context.Context, project *store.Project) error {
	if f.fault.Active() && f.failOnProjectUpdate {
		return errors.New("injected project settings update failure")
	}
	return f.Store.UpdateProject(ctx, project)
}

func (f *attachFaultStore) SetProjectAppResourceProvenance(ctx context.Context, projectID string, items []store.AppResourceProvenance) error {
	if f.fault.Active() && f.failOnProvSet {
		return errors.New("injected provenance set failure")
	}
	return f.Store.SetProjectAppResourceProvenance(ctx, projectID, items)
}

func setupAttachTestServer(t *testing.T, workstation bool, appFiles map[string][]byte) (*Server, store.Store, *fakeRemoteBundleGitHub, *store.Project) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	srv, st := testServer(t)
	srv.workstation = workstation
	stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	srv.SetStorage(stor)
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.ProjectTemplateBundles: true,
		experiments.ProjectApplications:    true,
	})

	fakeGH := &fakeRemoteBundleGitHub{
		refs: map[string]string{
			"refs/tags/v1.0.0": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			"refs/tags/v1.1.0": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		},
		filesByPath: map[string]map[string][]byte{
			"demo-app": appFiles,
		},
	}
	srv.templateGitHubClient = fakeGH.client(t)

	proj := &store.Project{
		ID:   api.NewUUID(),
		Name: "existing-proj",
		Slug: "existing-proj",
		SharedDirs: []api.SharedDir{
			{Name: "scratchpad"},
		},
	}
	if err := st.CreateProject(context.Background(), proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	return srv, st, fakeGH, proj
}

func standardAttachAppFiles() map[string][]byte {
	return map[string][]byte{
		"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: demo-app
  version: 1.0.0
application:
  mountName: demo-app
harnessConfigs:
  - slug: app-hc
    path: harness-configs/app-hc
templates:
  - slug: worker
    path: templates/worker
skills:
  - slug: helper-skill
    versions:
      - version: 1.0.0
        path: skills/helper-skill/1.0.0
skillInjections:
  - uri: skill://project/helper-skill@1.0.0
    as: helper-skill
preStartHook:
  slug: init
  path: hooks/pre-start/init.sh
envVars:
  - key: APP_ENV
    value: from-app
  - key: SECRET_TOKEN
    value: should-not-replace
settings:
  defaultMaxTurns: 40
`),
		"harness-configs/app-hc/config.yaml": []byte("harness: claude\n"),
		"templates/worker/scion-agent.yaml":  []byte("default_harness_config: app-hc\n"),
		"skills/helper-skill/1.0.0/SKILL.md": []byte("# Helper Skill\n"),
		"hooks/pre-start/init.sh":            []byte("#!/bin/sh\necho app-init\n"),
		"bin/demo-tool":                      []byte("#!/bin/sh\necho demo\n"),
	}
}

func TestProjectApp_Attach_P12579(t *testing.T) {
	const srcURL = "https://github.com/acme/apps/tree/v1.0.0/demo-app"

	t.Run("EmptyProjectAttachAndAlreadyBound", func(t *testing.T) {
		srv, st, _, proj := setupAttachTestServer(t, false, standardAttachAppFiles())
		ctx := context.Background()

		// 1. Dry-run preview
		dryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL: srcURL,
			DryRun:    true,
		})
		if dryRec.Code != http.StatusOK {
			t.Fatalf("dry-run attach = %d (%s)", dryRec.Code, dryRec.Body.String())
		}
		var dryResp ProjectAppUpgradeResponse
		if err := json.Unmarshal(dryRec.Body.Bytes(), &dryResp); err != nil {
			t.Fatalf("decode dryResp: %v", err)
		}
		if !dryResp.DryRun || dryResp.SnapshotDigest == "" || dryResp.SourceCommit == "" || dryResp.Binding != nil {
			t.Fatalf("unexpected dryResp: %+v", dryResp)
		}
		if !dryResp.Plan.RequiresAcknowledgement() {
			t.Fatalf("expected executable changes requiring acknowledgement")
		}
		// Dry-run must not bind project.
		if _, err := st.GetProjectAppBinding(ctx, proj.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("expected project unbound after dry-run, got %v", err)
		}

		// 2. Missing executable ack -> 422
		noAckRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL:            srcURL,
			ExpectedDigest:       dryResp.SnapshotDigest,
			ExpectedSourceCommit: dryResp.SourceCommit,
		})
		if noAckRec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("no-ack attach = %d (%s), want 422", noAckRec.Code, noAckRec.Body.String())
		}

		// 3. Real apply -> 200 OK
		applyRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL:                    srcURL,
			ExpectedDigest:               dryResp.SnapshotDigest,
			ExpectedSourceCommit:         dryResp.SourceCommit,
			AcknowledgeExecutableContent: true,
		})
		if applyRec.Code != http.StatusOK {
			t.Fatalf("apply attach = %d (%s)", applyRec.Code, applyRec.Body.String())
		}
		var applyResp ProjectAppUpgradeResponse
		if err := json.Unmarshal(applyRec.Body.Bytes(), &applyResp); err != nil {
			t.Fatalf("decode applyResp: %v", err)
		}
		if applyResp.Binding == nil || applyResp.Binding.ApplyState != store.AppApplyStateOK || applyResp.Binding.Revision != 2 {
			t.Fatalf("unexpected binding after attach: %+v", applyResp.Binding)
		}

		// 4. Second attach on already-bound project -> 409 app_already_bound
		dupRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL: srcURL,
			DryRun:    true,
		})
		if dupRec.Code != http.StatusConflict || !strings.Contains(dupRec.Body.String(), ErrCodeAppAlreadyBound) {
			t.Fatalf("duplicate attach = %d (%s), want 409 %s", dupRec.Code, dupRec.Body.String(), ErrCodeAppAlreadyBound)
		}
	})

	t.Run("CollisionsSensitiveEnvAndResolutions", func(t *testing.T) {
		srv, st, _, proj := setupAttachTestServer(t, false, standardAttachAppFiles())
		ctx := context.Background()

		// Pre-populate colliding user-owned resources.
		if err := st.CreateTemplate(ctx, &store.Template{
			ID: api.NewUUID(), Name: "worker", Slug: "worker",
			Scope: store.TemplateScopeProject, ScopeID: proj.ID, Status: store.TemplateStatusActive,
		}); err != nil {
			t.Fatalf("CreateTemplate: %v", err)
		}
		if err := st.CreateSkill(ctx, &store.Skill{
			ID: api.NewUUID(), Name: "helper-skill", Slug: "helper-skill",
			Scope: store.SkillScopeProject, ScopeID: proj.ID,
		}); err != nil {
			t.Fatalf("CreateSkill: %v", err)
		}
		if _, err := st.CreateProjectPreStartHook(ctx, &store.ProjectPreStartHook{
			ID: api.NewUUID(), ProjectID: proj.ID, Name: "custom-hook", Slug: "custom-hook",
			Script: "#!/bin/sh\necho custom\n", Status: store.ProjectPreStartHookStatusActive,
		}); err != nil {
			t.Fatalf("CreateProjectPreStartHook: %v", err)
		}
		if err := st.CreateEnvVar(ctx, &store.EnvVar{
			ID: api.NewUUID(), Key: "SECRET_TOKEN", Value: "top-secret-plaintext",
			Scope: store.ScopeProject, ScopeID: proj.ID, Sensitive: true,
		}); err != nil {
			t.Fatalf("CreateEnvVar sensitive: %v", err)
		}
		if err := st.CreateEnvVar(ctx, &store.EnvVar{
			ID: api.NewUUID(), Key: "APP_ENV", Value: "user-val",
			Scope: store.ScopeProject, ScopeID: proj.ID, Sensitive: false,
		}); err != nil {
			t.Fatalf("CreateEnvVar plain: %v", err)
		}

		// Dry-run surfaces conflicts and NEVER leaks sensitive env var plaintext.
		dryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL: srcURL,
			DryRun:    true,
		})
		if dryRec.Code != http.StatusOK {
			t.Fatalf("dry-run with conflicts = %d (%s)", dryRec.Code, dryRec.Body.String())
		}
		if strings.Contains(dryRec.Body.String(), "top-secret-plaintext") {
			t.Fatalf("SECURITY: sensitive env var plaintext leaked in attach dry-run response!")
		}
		var dryResp ProjectAppUpgradeResponse
		_ = json.Unmarshal(dryRec.Body.Bytes(), &dryResp)
		if len(dryResp.Plan.Conflicts) < 3 {
			t.Fatalf("expected >=3 conflicts (template, skill, active hook), got %+v", dryResp.Plan.Conflicts)
		}

		// Attempting to replace sensitive env var -> 422 validation_error
		secRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL:   srcURL,
			DryRun:      true,
			Resolutions: map[string]string{"env-var/SECRET_TOKEN": "replace"},
		})
		if secRec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("replace sensitive env var = %d (%s), want 422", secRec.Code, secRec.Body.String())
		}

		// Apply without resolutions -> 409 import_conflicts
		unresRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL:                    srcURL,
			ExpectedDigest:               dryResp.SnapshotDigest,
			ExpectedSourceCommit:         dryResp.SourceCommit,
			AcknowledgeExecutableContent: true,
		})
		if unresRec.Code != http.StatusConflict || !strings.Contains(unresRec.Body.String(), errCodeImportConflicts) {
			t.Fatalf("unresolved attach = %d (%s), want 409 %s", unresRec.Code, unresRec.Body.String(), errCodeImportConflicts)
		}

		// Resolve template=replace, skill=rename:helper-app, hook=keep, env-var/APP_ENV=replace.
		resolutions := map[string]string{
			"template/worker":     "replace",
			"skill/helper-skill":  "rename:helper-app",
			"pre-start-hook/init": "keep",
			"env-var/APP_ENV":     "replace",
		}
		applyRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL:                    srcURL,
			ExpectedDigest:               dryResp.SnapshotDigest,
			ExpectedSourceCommit:         dryResp.SourceCommit,
			AcknowledgeExecutableContent: true,
			Resolutions:                  resolutions,
		})
		if applyRec.Code != http.StatusOK {
			t.Fatalf("resolved attach = %d (%s)", applyRec.Code, applyRec.Body.String())
		}

		// Verify replaced template is now managed_by=app.
		tmpl, err := st.GetTemplateBySlug(ctx, "worker", store.TemplateScopeProject, proj.ID)
		if err != nil || tmpl.ManagedBy != store.ManagedByApp {
			t.Fatalf("replaced template = %+v, err=%v; want managed_by=app", tmpl, err)
		}
		// Verify renamed skill exists with app_slug=helper-skill while user's original stays unmanaged.
		origSkill, err := st.GetSkillBySlug(ctx, "helper-skill", store.SkillScopeProject, proj.ID)
		if err != nil || origSkill.ManagedBy != "" {
			t.Fatalf("original user skill should stay unmanaged: %+v, err=%v", origSkill, err)
		}
		renamedSkill, err := st.GetSkillBySlug(ctx, "helper-app", store.SkillScopeProject, proj.ID)
		if err != nil || renamedSkill.ManagedBy != store.ManagedByApp || renamedSkill.AppSlug != "helper-skill" {
			t.Fatalf("renamed skill = %+v, err=%v", renamedSkill, err)
		}
		// Verify user's active hook was preserved (keep).
		hooks, _ := st.ListProjectPreStartHooks(ctx, proj.ID)
		if len(hooks) != 1 || hooks[0].Slug != "custom-hook" || hooks[0].Status != store.ProjectPreStartHookStatusActive {
			t.Fatalf("expected user active hook preserved, got %+v", hooks)
		}
		// Verify APP_ENV was replaced & marked managed_by=app while SECRET_TOKEN remained untouched.
		plainEV, _ := st.GetEnvVar(ctx, "APP_ENV", store.ScopeProject, proj.ID)
		if plainEV.Value != "from-app" || plainEV.ManagedBy != store.ManagedByApp {
			t.Fatalf("APP_ENV = %+v, want value=from-app managed_by=app", plainEV)
		}
		secEV, _ := st.GetEnvVar(ctx, "SECRET_TOKEN", store.ScopeProject, proj.ID)
		if secEV.Value != "top-secret-plaintext" || secEV.ManagedBy != "" || !secEV.Sensitive {
			t.Fatalf("SECRET_TOKEN was altered: %+v", secEV)
		}
	})

	t.Run("MountNameCollisionIncludingDefaultSharedDirs", func(t *testing.T) {
		files := standardAttachAppFiles()
		files["scion-project.yaml"] = []byte(strings.ReplaceAll(string(files["scion-project.yaml"]), "mountName: demo-app", "mountName: scratchpad"))
		srv, st, _, proj := setupAttachTestServer(t, false, files)

		// Even with empty project.SharedDirs, fallback to default shared dirs ("scratchpad") catches collision (SEC-7).
		proj.SharedDirs = nil
		if err := st.UpdateProject(context.Background(), proj); err != nil {
			t.Fatalf("UpdateProject: %v", err)
		}
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL: srcURL,
			DryRun:    true,
		})
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), ErrCodeAppMountNameConflict) {
			t.Fatalf("mount collision = %d (%s), want 409 %s", rec.Code, rec.Body.String(), ErrCodeAppMountNameConflict)
		}
	})

	t.Run("CommitAndDigestPinningTOCTOU", func(t *testing.T) {
		srv, _, fakeGH, proj := setupAttachTestServer(t, false, standardAttachAppFiles())

		dryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL: srcURL,
			DryRun:    true,
		})
		var dryResp ProjectAppUpgradeResponse
		_ = json.Unmarshal(dryRec.Body.Bytes(), &dryResp)

		// Simulate upstream commit moving between preview and apply.
		fakeGH.refs["refs/tags/v1.0.0"] = "cccccccccccccccccccccccccccccccccccccccc"

		movedRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL:                    srcURL,
			ExpectedDigest:               dryResp.SnapshotDigest,
			ExpectedSourceCommit:         dryResp.SourceCommit,
			AcknowledgeExecutableContent: true,
		})
		if movedRec.Code != http.StatusConflict || !strings.Contains(movedRec.Body.String(), projectbundle.ErrCodeIntegrityMismatch) {
			t.Fatalf("moved commit = %d (%s), want 409 %s", movedRec.Code, movedRec.Body.String(), projectbundle.ErrCodeIntegrityMismatch)
		}

		// Bad digest pin -> 409 integrity_mismatch.
		fakeGH.refs["refs/tags/v1.0.0"] = dryResp.SourceCommit
		badDigestRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL:                    srcURL,
			ExpectedDigest:               "sha256:0000000000000000000000000000000000000000000000000000000000000000",
			ExpectedSourceCommit:         dryResp.SourceCommit,
			AcknowledgeExecutableContent: true,
		})
		if badDigestRec.Code != http.StatusConflict || !strings.Contains(badDigestRec.Body.String(), projectbundle.ErrCodeIntegrityMismatch) {
			t.Fatalf("bad digest = %d (%s), want 409 %s", badDigestRec.Code, badDigestRec.Body.String(), projectbundle.ErrCodeIntegrityMismatch)
		}
	})

	t.Run("LocalSourceWorkstationAllowedHostedRefused", func(t *testing.T) {
		localDir := t.TempDir()
		for rel, data := range standardAttachAppFiles() {
			p := filepath.Join(localDir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			if err := os.WriteFile(p, data, 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
		}

		// Hosted Hub refuses local source (both auto-detected path and explicit sourceKind="local").
		hostedSrv, _, _, hostedProj := setupAttachTestServer(t, false, standardAttachAppFiles())
		for _, req := range []ProjectAppAttachRequest{
			{SourceURL: localDir, DryRun: true},
			{SourceURL: localDir, SourceKind: store.AppSourceKindLocal, DryRun: true},
		} {
			rec := doRequest(t, hostedSrv, http.MethodPost, "/api/v1/projects/"+hostedProj.ID+"/app/attach", req)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), ErrCodeAppLocalSourceRefused) {
				t.Fatalf("hosted local attach = %d (%s), want 403 %s", rec.Code, rec.Body.String(), ErrCodeAppLocalSourceRefused)
			}
		}

		// Workstation Hub allows local attach and rejects non-empty expectedSourceCommit with 409.
		wsSrv, _, _, wsProj := setupAttachTestServer(t, true, standardAttachAppFiles())
		dryRec := doRequest(t, wsSrv, http.MethodPost, "/api/v1/projects/"+wsProj.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL: localDir,
			DryRun:    true,
		})
		if dryRec.Code != http.StatusOK {
			t.Fatalf("workstation local dry-run = %d (%s)", dryRec.Code, dryRec.Body.String())
		}
		var dryResp ProjectAppUpgradeResponse
		_ = json.Unmarshal(dryRec.Body.Bytes(), &dryResp)

		badCommitRec := doRequest(t, wsSrv, http.MethodPost, "/api/v1/projects/"+wsProj.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL:                    localDir,
			ExpectedDigest:               dryResp.SnapshotDigest,
			ExpectedSourceCommit:         "unexpected-commit",
			AcknowledgeExecutableContent: true,
		})
		if badCommitRec.Code != http.StatusConflict || !strings.Contains(badCommitRec.Body.String(), projectbundle.ErrCodeIntegrityMismatch) {
			t.Fatalf("local with expectedSourceCommit = %d (%s), want 409 %s", badCommitRec.Code, badCommitRec.Body.String(), projectbundle.ErrCodeIntegrityMismatch)
		}

		applyRec := doRequest(t, wsSrv, http.MethodPost, "/api/v1/projects/"+wsProj.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL:                    localDir,
			ExpectedDigest:               dryResp.SnapshotDigest,
			AcknowledgeExecutableContent: true,
		})
		if applyRec.Code != http.StatusOK {
			t.Fatalf("workstation local apply = %d (%s)", applyRec.Code, applyRec.Body.String())
		}
	})

	t.Run("DetachThenReattachAdoptRoundTrip", func(t *testing.T) {
		srv, st, _, proj := setupAttachTestServer(t, false, standardAttachAppFiles())
		ctx := context.Background()

		// 1. Initial attach.
		dry1 := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL: srcURL, DryRun: true,
		})
		var d1 ProjectAppUpgradeResponse
		_ = json.Unmarshal(dry1.Body.Bytes(), &d1)

		apply1 := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL: srcURL, ExpectedDigest: d1.SnapshotDigest, ExpectedSourceCommit: d1.SourceCommit,
			AcknowledgeExecutableContent: true,
		})
		if apply1.Code != http.StatusOK {
			t.Fatalf("initial attach = %d (%s)", apply1.Code, apply1.Body.String())
		}
		var a1 ProjectAppUpgradeResponse
		_ = json.Unmarshal(apply1.Body.Bytes(), &a1)

		// 2. Detach.
		detRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/app/detach", ProjectAppDetachRequest{
			ExpectedRevision: a1.Binding.Revision,
		})
		if detRec.Code != http.StatusOK {
			t.Fatalf("detach = %d (%s)", detRec.Code, detRec.Body.String())
		}

		// 3. Re-attach dry-run offers "adopt" for all unchanged detached items.
		dry2 := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL: srcURL, DryRun: true,
		})
		if dry2.Code != http.StatusOK {
			t.Fatalf("re-attach dry-run = %d (%s)", dry2.Code, dry2.Body.String())
		}
		var d2 ProjectAppUpgradeResponse
		_ = json.Unmarshal(dry2.Body.Bytes(), &d2)
		resolutions := make(map[string]string)
		for _, c := range d2.Plan.Conflicts {
			hasAdopt := false
			for _, o := range c.Options {
				if o == "adopt" {
					hasAdopt = true
				}
			}
			if !hasAdopt {
				t.Fatalf("expected adopt option for unchanged detached item %s, got %+v", c.ItemID, c.Options)
			}
			resolutions[c.ItemID] = "adopt"
		}

		// 4. Re-attach apply with adopt succeeds and restores managed_by=app.
		apply2 := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL: srcURL, ExpectedDigest: d2.SnapshotDigest, ExpectedSourceCommit: d2.SourceCommit,
			AcknowledgeExecutableContent: true,
			Resolutions:                  resolutions,
		})
		if apply2.Code != http.StatusOK {
			t.Fatalf("re-attach adopt apply = %d (%s)", apply2.Code, apply2.Body.String())
		}
		tmpl, err := st.GetTemplateBySlug(ctx, "worker", store.TemplateScopeProject, proj.ID)
		if err != nil || tmpl.ManagedBy != store.ManagedByApp {
			t.Fatalf("expected adopted template managed_by=app, got %+v, err=%v", tmpl, err)
		}
	})

	t.Run("ExperimentOffReturns404", func(t *testing.T) {
		srv, _, _, proj := setupAttachTestServer(t, false, standardAttachAppFiles())
		setExperimentOverrides(t, srv, map[string]bool{
			experiments.ProjectTemplateBundles: true,
			experiments.ProjectApplications:    false,
		})
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL: srcURL, DryRun: true,
		})
		if rec.Code != http.StatusNotFound {
			t.Fatalf("experiment off attach = %d (%s), want 404", rec.Code, rec.Body.String())
		}
	})

	t.Run("MidApplyFailureBeforeAndAfterReplace", func(t *testing.T) {
		makeFaultServer := func(t *testing.T) (*Server, store.Store, *attachFaultStore, *storeFaultSwitch, *store.Project) {
			t.Helper()
			t.Setenv("HOME", t.TempDir())
			srv, st := testServer(t)
			wrap, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *attachFaultStore {
				return &attachFaultStore{Store: inner, fault: f}
			})
			stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
			if err != nil {
				t.Fatalf("NewLocal: %v", err)
			}
			srv.SetStorage(stor)
			setExperimentOverrides(t, srv, map[string]bool{
				experiments.ProjectTemplateBundles: true,
				experiments.ProjectApplications:    true,
			})
			fakeGH := &fakeRemoteBundleGitHub{
				refs:        map[string]string{"refs/tags/v1.0.0": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
				filesByPath: map[string]map[string][]byte{"demo-app": standardAttachAppFiles()},
			}
			srv.templateGitHubClient = fakeGH.client(t)
			proj := &store.Project{ID: api.NewUUID(), Name: "fault-proj", Slug: "fault-proj"}
			if err := st.CreateProject(context.Background(), proj); err != nil {
				t.Fatalf("CreateProject: %v", err)
			}
			return srv, st, wrap, fault, proj
		}

		// Case A: Failure before any replace -> clean rollback to unbound.
		srvA, stA, wrapA, faultA, projA := makeFaultServer(t)
		dryA := doRequest(t, srvA, http.MethodPost, "/api/v1/projects/"+projA.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL: srcURL, DryRun: true,
		})
		var dA ProjectAppUpgradeResponse
		_ = json.Unmarshal(dryA.Body.Bytes(), &dA)
		wrapA.failOnCreate = true
		faultA.Arm()
		failA := doRequest(t, srvA, http.MethodPost, "/api/v1/projects/"+projA.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL: srcURL, ExpectedDigest: dA.SnapshotDigest, ExpectedSourceCommit: dA.SourceCommit,
			AcknowledgeExecutableContent: true,
		})
		if failA.Code != http.StatusInternalServerError {
			t.Fatalf("Case A: expected 500, got %d (%s)", failA.Code, failA.Body.String())
		}
		if strings.Contains(failA.Body.String(), "injected skill create failure") {
			t.Fatalf("Case A: raw internal error leaked in HTTP 500 body: %s", failA.Body.String())
		}
		if _, err := stA.GetProjectAppBinding(context.Background(), projA.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("Case A: expected clean rollback to unbound, got err=%v", err)
		}

		// Case B: Failure after in-place replace -> apply_state = "failed" and no raw error leak.
		srvB, stB, wrapB, faultB, projB := makeFaultServer(t)
		if err := stB.CreateTemplate(context.Background(), &store.Template{
			ID: api.NewUUID(), Name: "worker", Slug: "worker",
			Scope: store.TemplateScopeProject, ScopeID: projB.ID, Status: store.TemplateStatusActive,
		}); err != nil {
			t.Fatalf("CreateTemplate: %v", err)
		}
		resB := map[string]string{"template/worker": "replace"}
		dryB := doRequest(t, srvB, http.MethodPost, "/api/v1/projects/"+projB.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL: srcURL, DryRun: true, Resolutions: resB,
		})
		var dB ProjectAppUpgradeResponse
		_ = json.Unmarshal(dryB.Body.Bytes(), &dB)
		wrapB.failOnProvSet = true
		faultB.Arm()
		failB := doRequest(t, srvB, http.MethodPost, "/api/v1/projects/"+projB.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL: srcURL, ExpectedDigest: dB.SnapshotDigest, ExpectedSourceCommit: dB.SourceCommit,
			AcknowledgeExecutableContent: true, Resolutions: resB,
		})
		if failB.Code != http.StatusInternalServerError || !strings.Contains(failB.Body.String(), `"partialMutation":true`) {
			t.Fatalf("Case B: expected 500 with partialMutation:true, got %d (%s)", failB.Code, failB.Body.String())
		}
		if strings.Contains(failB.Body.String(), "injected provenance set failure") {
			t.Fatalf("Case B: raw internal error leaked in HTTP 500 body: %s", failB.Body.String())
		}
		gotB, err := stB.GetProjectAppBinding(context.Background(), projB.ID)
		if err != nil || gotB.ApplyState != store.AppApplyStateFailed {
			t.Fatalf("Case B: expected binding apply_state=failed, got %+v err=%v", gotB, err)
		}

		// Case C: Failure at pre-start hook creation leaves neither settings nor skill injections mutated and cleanly rolls back.
		srvC, stC, wrapC, faultC, projC := makeFaultServer(t)
		dryC := doRequest(t, srvC, http.MethodPost, "/api/v1/projects/"+projC.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL: srcURL, DryRun: true,
		})
		var dC ProjectAppUpgradeResponse
		_ = json.Unmarshal(dryC.Body.Bytes(), &dC)
		wrapC.failOnHookCreate = true
		faultC.Arm()
		failC := doRequest(t, srvC, http.MethodPost, "/api/v1/projects/"+projC.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL: srcURL, ExpectedDigest: dC.SnapshotDigest, ExpectedSourceCommit: dC.SourceCommit,
			AcknowledgeExecutableContent: true,
		})
		if failC.Code != http.StatusInternalServerError || !strings.Contains(failC.Body.String(), `"partialMutation":false`) {
			t.Fatalf("Case C: expected 500 with partialMutation:false, got %d (%s)", failC.Code, failC.Body.String())
		}
		if strings.Contains(failC.Body.String(), "injected pre-start hook create failure") {
			t.Fatalf("Case C: raw internal error leaked in HTTP 500 body: %s", failC.Body.String())
		}
		if _, err := stC.GetProjectAppBinding(context.Background(), projC.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("Case C: expected clean rollback to unbound, got err=%v", err)
		}
		if inj, _ := stC.ListSkillInjections(context.Background(), store.SkillInjectionScopeProject, projC.ID); len(inj) != 0 {
			t.Fatalf("Case C: skill injections were mutated despite clean rollback claim: %+v", inj)
		}
		if freshC, _ := stC.GetProject(context.Background(), projC.ID); len(freshC.Annotations) != 0 {
			t.Fatalf("Case C: project settings annotations were mutated despite clean rollback claim: %+v", freshC.Annotations)
		}

		// Case D: Failure during project settings update after skill injections were written marks apply_state=failed with partialMutation:true.
		srvD, stD, wrapD, faultD, projD := makeFaultServer(t)
		dryD := doRequest(t, srvD, http.MethodPost, "/api/v1/projects/"+projD.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL: srcURL, DryRun: true,
		})
		var dD ProjectAppUpgradeResponse
		_ = json.Unmarshal(dryD.Body.Bytes(), &dD)
		wrapD.failOnProjectUpdate = true
		faultD.Arm()
		failD := doRequest(t, srvD, http.MethodPost, "/api/v1/projects/"+projD.ID+"/app/attach", ProjectAppAttachRequest{
			SourceURL: srcURL, ExpectedDigest: dD.SnapshotDigest, ExpectedSourceCommit: dD.SourceCommit,
			AcknowledgeExecutableContent: true,
		})
		if failD.Code != http.StatusInternalServerError || !strings.Contains(failD.Body.String(), `"partialMutation":true`) {
			t.Fatalf("Case D: expected 500 with partialMutation:true, got %d (%s)", failD.Code, failD.Body.String())
		}
		if strings.Contains(failD.Body.String(), "injected project settings update failure") {
			t.Fatalf("Case D: raw internal error leaked in HTTP 500 body: %s", failD.Body.String())
		}
		gotD, err := stD.GetProjectAppBinding(context.Background(), projD.ID)
		if err != nil || gotD.ApplyState != store.AppApplyStateFailed {
			t.Fatalf("Case D: expected binding apply_state=failed, got %+v err=%v", gotD, err)
		}
	})
}
