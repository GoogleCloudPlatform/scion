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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
)

type fakeBundleProjectsService struct {
	hubclient.ProjectService
	inventory      *hubclient.ExportProjectBundleInventory
	inventoryErr   error
	lastInvSel     *hubclient.ProjectBundleSelection
	inventoryCalls int

	exportResult *hubclient.ExportProjectBundleResult
	exportErr    error
	lastExport   *hubclient.ExportProjectBundleRequest
	exportCalls  int

	plan          *hubclient.ImportProjectBundlePlan
	dryRunFn      func(req hubclient.ImportProjectBundleRequest) (*hubclient.ImportProjectBundlePlan, error)
	dryRunReqs    []hubclient.ImportProjectBundleRequest
	dryRunReaders []bool // true if non-nil bundle reader was passed
	importResp    *hubclient.ImportProjectBundleResponse
	importErr     error
	lastImport    hubclient.ImportProjectBundleRequest
	importReader  bool // true if non-nil bundle reader was passed
	importCalls   int
}

func (f *fakeBundleProjectsService) ExportInventory(_ context.Context, _ string, sel *hubclient.ProjectBundleSelection) (*hubclient.ExportProjectBundleInventory, error) {
	f.inventoryCalls++
	f.lastInvSel = sel
	if f.inventoryErr != nil {
		return nil, f.inventoryErr
	}
	return f.inventory, nil
}

func (f *fakeBundleProjectsService) Export(_ context.Context, _ string, req *hubclient.ExportProjectBundleRequest) (*hubclient.ExportProjectBundleResult, error) {
	f.exportCalls++
	f.lastExport = req
	if f.exportErr != nil {
		return nil, f.exportErr
	}
	return f.exportResult, nil
}

func (f *fakeBundleProjectsService) ImportDryRun(_ context.Context, req hubclient.ImportProjectBundleRequest, r io.Reader) (*hubclient.ImportProjectBundlePlan, error) {
	// Snapshot resolutions map so later mutations by caller do not alter recorded history.
	if req.Resolutions != nil {
		cp := make(map[string]string, len(req.Resolutions))
		for k, v := range req.Resolutions {
			cp[k] = v
		}
		req.Resolutions = cp
	}
	f.dryRunReqs = append(f.dryRunReqs, req)
	f.dryRunReaders = append(f.dryRunReaders, r != nil)
	if f.dryRunFn != nil {
		return f.dryRunFn(req)
	}
	return f.plan, nil
}

func (f *fakeBundleProjectsService) Import(_ context.Context, req hubclient.ImportProjectBundleRequest, r io.Reader) (*hubclient.ImportProjectBundleResponse, error) {
	f.lastImport = req
	f.importReader = r != nil
	f.importCalls++
	if f.importErr != nil {
		return nil, f.importErr
	}
	return f.importResp, nil
}

func TestProjectBundleCommands_Gates(t *testing.T) {
	// AC-C1: project export and project import are human-only; project bundle validate is agent-allowed.
	if agentAllowed["project.export"] {
		t.Error("project.export must be human-only (absent from agentAllowed)")
	}
	if agentAllowed["project.import"] {
		t.Error("project.import must be human-only (absent from agentAllowed)")
	}
	if !agentAllowed["project.bundle"] {
		t.Error("project.bundle must be listed in agentAllowed")
	}
	if !agentAllowed["project.bundle.validate"] {
		t.Error("project.bundle.validate must be listed in agentAllowed")
	}

	// AC-C1: all three commands are visible on Windows.
	for _, path := range []string{
		"project.export",
		"project.import",
		"project.bundle",
		"project.bundle.validate",
	} {
		if !windowsAllowed[path] {
			t.Errorf("%s must be listed in windowsAllowed", path)
		}
	}
}

func TestRunProjectExport_WritesPrivateFileAndWarnings(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "out.scion-project.tgz")

	svc := &fakeBundleProjectsService{
		inventory: &hubclient.ExportProjectBundleInventory{
			Warnings: []string{"deselecting template/coder clears setting/defaultTemplate"},
		},
		exportResult: &hubclient.ExportProjectBundleResult{
			Data:     []byte("tgz-payload"),
			Digest:   "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			Filename: "demo-1.2.0.scion-project.tgz",
		},
	}

	var out bytes.Buffer
	err := runProjectExport(context.Background(), svc, &hubclient.Project{
		ID:   "p1",
		Name: "Demo",
		Slug: "demo",
	}, projectExportOptions{
		Output:      outPath,
		Include:     []string{"template/coder"},
		Exclude:     []string{"env/DEBUG"},
		Name:        "demo-bundle",
		Version:     "1.2.0",
		Description: "Demo template bundle",
		Out:         &out,
	})
	if err != nil {
		t.Fatalf("runProjectExport: %v", err)
	}

	got, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(got) != "tgz-payload" {
		t.Fatalf("unexpected file contents: %q", string(got))
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(outPath)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("expected 0600 permissions, got %o", perm)
		}
	}

	if svc.lastExport == nil || svc.lastExport.Metadata == nil || svc.lastExport.Selection == nil {
		t.Fatalf("expected metadata and selection in export request, got %+v", svc.lastExport)
	}
	if svc.lastExport.Metadata.Name != "demo-bundle" || svc.lastExport.Metadata.Version != "1.2.0" || svc.lastExport.Metadata.Description != "Demo template bundle" {
		t.Fatalf("unexpected metadata override: %+v", svc.lastExport.Metadata)
	}
	if !slices.Equal(svc.lastExport.Selection.Include, []string{"template/coder"}) ||
		!slices.Equal(svc.lastExport.Selection.Exclude, []string{"env/DEBUG"}) {
		t.Fatalf("unexpected selection: %+v", svc.lastExport.Selection)
	}
	if !strings.Contains(out.String(), "sha256:0123456789ab") {
		t.Fatalf("expected short digest in output, got:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "Warning: deselecting template/coder clears setting/defaultTemplate") {
		t.Fatalf("expected warning in output, got:\n%s", out.String())
	}
}

func TestRunProjectExport_ListAndJSON(t *testing.T) {
	svc := &fakeBundleProjectsService{
		inventory: &hubclient.ExportProjectBundleInventory{
			Items: []hubclient.ExportProjectBundleInventoryItem{
				{ID: "template/coder", Kind: "template", Slug: "coder", Mode: "full", DefaultSelected: true},
				{ID: "env/API_TOKEN", Kind: "env", Slug: "API_TOKEN", Mode: "declaration", DefaultSelected: true, Reason: "sensitive value omitted"},
				{ID: "sa/gcp-bot", Kind: "service-account", Slug: "gcp-bot", Mode: "excluded", DefaultSelected: false, Reason: "hub-specific GCP SA"},
			},
			Warnings: []string{"1 external skill injection omitted"},
		},
	}

	// Text --list
	var textOut bytes.Buffer
	if err := runProjectExport(context.Background(), svc, &hubclient.Project{ID: "p1", Name: "Demo"}, projectExportOptions{
		List:    true,
		Include: []string{"template/coder"},
		Out:     &textOut,
	}); err != nil {
		t.Fatalf("runProjectExport --list: %v", err)
	}
	if svc.exportCalls != 0 {
		t.Fatalf("expected 0 Export calls for --list, got %d", svc.exportCalls)
	}
	for _, want := range []string{"ID", "MODE", "DEFAULT", "REASON", "template/coder", "full", "yes", "env/API_TOKEN", "declaration", "sa/gcp-bot", "excluded", "hub-specific GCP SA", "Warning: 1 external skill injection omitted"} {
		if !strings.Contains(textOut.String(), want) {
			t.Fatalf("expected %q in --list output, got:\n%s", want, textOut.String())
		}
	}

	// JSON --list
	var jsonOut bytes.Buffer
	if err := runProjectExport(context.Background(), svc, &hubclient.Project{ID: "p1", Name: "Demo"}, projectExportOptions{
		List:    true,
		JSONOut: true,
		Out:     &jsonOut,
	}); err != nil {
		t.Fatalf("runProjectExport --list --json: %v", err)
	}
	var decoded hubclient.ExportProjectBundleInventory
	if err := json.Unmarshal(jsonOut.Bytes(), &decoded); err != nil {
		t.Fatalf("invalid JSON from --list --json: %v\n%s", err, jsonOut.String())
	}
	if len(decoded.Items) != 3 {
		t.Fatalf("expected 3 items in JSON inventory, got %d", len(decoded.Items))
	}
}

func TestRunProjectExport_ManifestOnly(t *testing.T) {
	manifestYAML := "apiVersion: scion.dev/v1alpha1\nkind: ProjectTemplateBundle\n"
	svc := &fakeBundleProjectsService{
		inventory: &hubclient.ExportProjectBundleInventory{
			Warnings: []string{"advisory warning"},
		},
		exportResult: &hubclient.ExportProjectBundleResult{
			Data:        []byte(manifestYAML),
			Digest:      "sha256:abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
			ContentType: "application/yaml",
		},
	}

	// Stdout YAML without -o
	var out bytes.Buffer
	if err := runProjectExport(context.Background(), svc, &hubclient.Project{ID: "p1", Name: "Demo"}, projectExportOptions{
		ManifestOnly: true,
		Out:          &out,
	}); err != nil {
		t.Fatalf("runProjectExport --manifest-only: %v", err)
	}
	if out.String() != manifestYAML {
		t.Fatalf("expected raw manifest YAML, got %q", out.String())
	}
	if svc.lastExport == nil || !svc.lastExport.ManifestOnly {
		t.Fatalf("expected ManifestOnly=true on export request")
	}

	// JSON --manifest-only without -o
	var jsonOut bytes.Buffer
	if err := runProjectExport(context.Background(), svc, &hubclient.Project{ID: "p1", Name: "Demo"}, projectExportOptions{
		ManifestOnly: true,
		JSONOut:      true,
		Out:          &jsonOut,
	}); err != nil {
		t.Fatalf("runProjectExport --manifest-only --json: %v", err)
	}
	var res ActionResult
	if err := json.Unmarshal(jsonOut.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal JSON result: %v", err)
	}
	if res.Details["manifest"] != manifestYAML {
		t.Fatalf("expected manifest in JSON details, got %+v", res.Details)
	}
	if res.Details["manifest_only"] != true {
		t.Fatalf("expected manifest_only=true in JSON details, got %+v", res.Details)
	}
}

func TestRunProjectImport_DryRunAndConfirmation(t *testing.T) {
	dir := t.TempDir()
	bundleFile := filepath.Join(dir, "demo.scion-project.tgz")
	if err := os.WriteFile(bundleFile, []byte("tgz-payload"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	wantDigest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	svc := &fakeBundleProjectsService{
		plan: &hubclient.ImportProjectBundlePlan{
			Digest: wantDigest,
			Name:   "Demo",
			Slug:   "demo",
			Manifest: hubclient.ImportProjectBundleManifestSummary{
				Name:    "demo",
				Version: "1.0.0",
			},
			Items: []hubclient.ImportProjectBundleItem{
				{ID: "template/coder", Kind: "template", Slug: "coder", FileCount: 2},
			},
			Checklist: []hubclient.ImportProjectBundleChecklistItem{
				{Kind: "secret", Key: "OPENAI_API_KEY", SecretType: "environment", Description: "API key"},
			},
		},
		importResp: &hubclient.ImportProjectBundleResponse{
			Project: &hubclient.Project{ID: "p2", Name: "Demo", Slug: "demo"},
			Digest:  wantDigest,
			Checklist: []hubclient.ImportProjectBundleChecklistItem{
				{Kind: "secret", Key: "OPENAI_API_KEY", SecretType: "environment", Description: "API key"},
			},
		},
	}

	// 1. --dry-run does not call Import and displays checklist.
	var out bytes.Buffer
	if err := runProjectImport(context.Background(), svc, bundleFile, projectImportOptions{
		DryRun:        true,
		AsTemplate:    true,
		GitRemote:     "https://github.com/example/app.git",
		WorkspaceMode: "git",
		Include:       []string{"template/coder"},
		Exclude:       []string{"env/FOO"},
		Out:           &out,
	}); err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if svc.importCalls != 0 {
		t.Fatalf("expected 0 import calls on dry-run, got %d", svc.importCalls)
	}
	if !strings.Contains(out.String(), "Setup checklist (1):") || !strings.Contains(out.String(), "OPENAI_API_KEY") {
		t.Fatalf("expected checklist in dry-run output, got:\n%s", out.String())
	}
	lastDry := svc.dryRunReqs[len(svc.dryRunReqs)-1]
	if !lastDry.AsTemplate || lastDry.GitRemote != "https://github.com/example/app.git" || lastDry.WorkspaceMode != "git" {
		t.Fatalf("flags not forwarded to dry-run: %+v", lastDry)
	}
	if lastDry.Selection == nil || !slices.Equal(lastDry.Selection.Include, []string{"template/coder"}) ||
		!slices.Equal(lastDry.Selection.Exclude, []string{"env/FOO"}) {
		t.Fatalf("selection not forwarded to dry-run: %+v", lastDry.Selection)
	}

	// 2. --dry-run --json outputs valid JSON plan.
	var dryJSON bytes.Buffer
	if err := runProjectImport(context.Background(), svc, bundleFile, projectImportOptions{
		DryRun:  true,
		JSONOut: true,
		Out:     &dryJSON,
	}); err != nil {
		t.Fatalf("dry-run --json failed: %v", err)
	}
	var gotPlan hubclient.ImportProjectBundlePlan
	if err := json.Unmarshal(dryJSON.Bytes(), &gotPlan); err != nil {
		t.Fatalf("invalid dry-run JSON: %v", err)
	}
	if gotPlan.Digest != wantDigest {
		t.Fatalf("plan digest = %q, want %q", gotPlan.Digest, wantDigest)
	}

	// 3. AC-C2: Non-TTY without --yes fails.
	err := runProjectImport(context.Background(), svc, bundleFile, projectImportOptions{
		IsTTY: false,
		Yes:   false,
		In:    strings.NewReader(""),
		Out:   &out,
	})
	if err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("expected non-interactive --yes refusal, got %v", err)
	}

	// 3b. --json without --yes also refuses when no acknowledgements are present.
	var jsonNoYesOut bytes.Buffer
	err = runProjectImport(context.Background(), svc, bundleFile, projectImportOptions{
		JSONOut: true,
		IsTTY:   true,
		Yes:     false,
		In:      strings.NewReader("y\n"),
		Out:     &jsonNoYesOut,
	})
	if err == nil || !strings.Contains(err.Error(), "--json") || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("expected --json refusal without --yes when no acks present, got %v", err)
	}
	if svc.importCalls != 0 {
		t.Fatalf("expected 0 import calls on --json refusal without --yes, got %d", svc.importCalls)
	}

	// 4. --yes pins expectedDigest, prints post-import checklist, and succeeds.
	var yesOut bytes.Buffer
	if err := runProjectImport(context.Background(), svc, bundleFile, projectImportOptions{
		Yes: true,
		Out: &yesOut,
	}); err != nil {
		t.Fatalf("import with --yes failed: %v", err)
	}
	if svc.importCalls != 1 {
		t.Fatalf("expected 1 import call, got %d", svc.importCalls)
	}
	if svc.lastImport.ExpectedDigest != wantDigest {
		t.Fatalf("expectedDigest = %q, want %q", svc.lastImport.ExpectedDigest, wantDigest)
	}
	if !strings.Contains(yesOut.String(), "Imported project \"Demo\"") || !strings.Contains(yesOut.String(), "OPENAI_API_KEY") {
		t.Fatalf("expected imported summary and checklist, got:\n%s", yesOut.String())
	}
}

func TestRunProjectImport_OnConflictModes(t *testing.T) {
	dir := t.TempDir()
	bundleFile := filepath.Join(dir, "conflict.scion-project.tgz")
	if err := os.WriteFile(bundleFile, []byte("tgz-payload"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	wantDigest := "sha256:1111111111111111111111111111111111111111111111111111111111111111"

	// Invalid --on-conflict fails fast.
	svcInvalid := &fakeBundleProjectsService{}
	if err := runProjectImport(context.Background(), svcInvalid, bundleFile, projectImportOptions{
		OnConflict: "overwrite",
		Yes:        true,
	}); err == nil || !strings.Contains(err.Error(), "invalid --on-conflict") {
		t.Fatalf("expected usage error for invalid --on-conflict, got %v", err)
	}

	// Default (--on-conflict=fail) blocks on conflict.
	svcFail := &fakeBundleProjectsService{
		plan: &hubclient.ImportProjectBundlePlan{
			Digest: wantDigest,
			Name:   "Demo",
			Slug:   "demo",
			Conflicts: []hubclient.ImportProjectBundleConflict{
				{ItemID: "template/default", Kind: "template", Slug: "default", Reason: "shadows global template"},
			},
		},
	}
	var out bytes.Buffer
	if err := runProjectImport(context.Background(), svcFail, bundleFile, projectImportOptions{
		OnConflict: "fail",
		Yes:        true,
		Out:        &out,
	}); err == nil || !strings.Contains(err.Error(), "naming conflict") {
		t.Fatalf("expected conflict block error, got %v", err)
	}
	if svcFail.importCalls != 0 {
		t.Fatalf("expected 0 import calls on conflict fail, got %d", svcFail.importCalls)
	}

	// --on-conflict=skip sends Resolutions{"template/default": "skip"} and succeeds.
	svcSkip := &fakeBundleProjectsService{
		dryRunFn: func(req hubclient.ImportProjectBundleRequest) (*hubclient.ImportProjectBundlePlan, error) {
			plan := &hubclient.ImportProjectBundlePlan{Digest: wantDigest, Name: "Demo", Slug: "demo"}
			if req.Resolutions["template/default"] != "skip" {
				plan.Conflicts = []hubclient.ImportProjectBundleConflict{
					{ItemID: "template/default", Kind: "template", Slug: "default", Reason: "shadows global template"},
				}
			}
			return plan, nil
		},
		importResp: &hubclient.ImportProjectBundleResponse{
			Project: &hubclient.Project{ID: "p-skip", Name: "Demo", Slug: "demo"},
			Digest:  wantDigest,
		},
	}
	if err := runProjectImport(context.Background(), svcSkip, bundleFile, projectImportOptions{
		OnConflict: "skip",
		Yes:        true,
		Out:        &out,
	}); err != nil {
		t.Fatalf("import --on-conflict=skip failed: %v", err)
	}
	if svcSkip.lastImport.Resolutions["template/default"] != "skip" {
		t.Fatalf("expected skip resolution, got %+v", svcSkip.lastImport.Resolutions)
	}

	// --on-conflict=rename appends -2, then -3 when -2 also collides.
	svcRename := &fakeBundleProjectsService{
		dryRunFn: func(req hubclient.ImportProjectBundleRequest) (*hubclient.ImportProjectBundlePlan, error) {
			plan := &hubclient.ImportProjectBundlePlan{Digest: wantDigest, Name: "Demo", Slug: "demo"}
			switch req.Resolutions["template/default"] {
			case "":
				plan.Conflicts = []hubclient.ImportProjectBundleConflict{
					{ItemID: "template/default", Kind: "template", Slug: "default", Reason: "shadows global"},
				}
			case "rename:default-2":
				plan.Conflicts = []hubclient.ImportProjectBundleConflict{
					{ItemID: "template/default", Kind: "template", Slug: "default-2", Reason: "default-2 also shadows global"},
				}
			case "rename:default-3":
				// Resolved!
			default:
				t.Errorf("unexpected resolution: %q", req.Resolutions["template/default"])
			}
			return plan, nil
		},
		importResp: &hubclient.ImportProjectBundleResponse{
			Project: &hubclient.Project{ID: "p-rename", Name: "Demo", Slug: "demo"},
			Digest:  wantDigest,
		},
	}
	if err := runProjectImport(context.Background(), svcRename, bundleFile, projectImportOptions{
		OnConflict: "rename",
		Yes:        true,
		Out:        &out,
	}); err != nil {
		t.Fatalf("import --on-conflict=rename failed: %v", err)
	}
	if svcRename.lastImport.Resolutions["template/default"] != "rename:default-3" {
		t.Fatalf("expected rename:default-3 resolution, got %+v", svcRename.lastImport.Resolutions)
	}
	if len(svcRename.dryRunReqs) != 3 {
		t.Fatalf("expected 3 dry-run calls (initial, -2, -3), got %d", len(svcRename.dryRunReqs))
	}

	// --on-conflict=rename retries -3 when -2 collides with another item in the bundle (planner violation).
	svcBundleCollision := &fakeBundleProjectsService{
		dryRunFn: func(req hubclient.ImportProjectBundleRequest) (*hubclient.ImportProjectBundlePlan, error) {
			plan := &hubclient.ImportProjectBundlePlan{Digest: wantDigest, Name: "Demo", Slug: "demo"}
			switch req.Resolutions["template/default"] {
			case "":
				plan.Conflicts = []hubclient.ImportProjectBundleConflict{
					{ItemID: "template/default", Kind: "template", Slug: "default", Reason: "shadows global"},
				}
			case "rename:default-2":
				plan.Violations = []hubclient.ImportProjectBundleViolation{
					{ItemID: "template/default", Code: "validation_error", Message: `renamed template slug "default-2" collides with another template in the bundle`},
				}
			case "rename:default-3":
				// Resolved!
			default:
				t.Errorf("unexpected resolution: %q", req.Resolutions["template/default"])
			}
			return plan, nil
		},
		importResp: &hubclient.ImportProjectBundleResponse{
			Project: &hubclient.Project{ID: "p-rename-bundle", Name: "Demo", Slug: "demo"},
			Digest:  wantDigest,
		},
	}
	if err := runProjectImport(context.Background(), svcBundleCollision, bundleFile, projectImportOptions{
		OnConflict: "rename",
		Yes:        true,
		Out:        &out,
	}); err != nil {
		t.Fatalf("import --on-conflict=rename with bundle collision failed: %v", err)
	}
	if svcBundleCollision.lastImport.Resolutions["template/default"] != "rename:default-3" {
		t.Fatalf("expected rename:default-3 resolution after bundle collision, got %+v", svcBundleCollision.lastImport.Resolutions)
	}
	if len(svcBundleCollision.dryRunReqs) != 3 {
		t.Fatalf("expected 3 dry-run calls (initial, -2 collision, -3 resolved), got %d", len(svcBundleCollision.dryRunReqs))
	}
}

func TestRunProjectImport_DisplaysAcknowledgementsBeforePrompt(t *testing.T) {
	dir := t.TempDir()
	bundleFile := filepath.Join(dir, "hook.scion-project.tgz")
	if err := os.WriteFile(bundleFile, []byte("tgz-payload"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	wantDigest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	hookScript := "#!/bin/sh\necho visible-hook-body\n"
	hookSHA := "deadbeef0123456789"
	svc := &fakeBundleProjectsService{
		plan: &hubclient.ImportProjectBundlePlan{
			Digest: wantDigest,
			Name:   "Hook Demo",
			Slug:   "hook-demo",
			Manifest: hubclient.ImportProjectBundleManifestSummary{
				Name: "hook-demo",
			},
			Acknowledgements: []hubclient.ImportProjectBundleAcknowledgement{
				{
					ItemID: "hook/setup",
					Kind:   "pre_start_hook",
					Title:  `Pre-start hook "Setup"`,
					Script: hookScript,
					SHA256: hookSHA,
				},
			},
		},
		importResp: &hubclient.ImportProjectBundleResponse{
			Project: &hubclient.Project{ID: "p3", Name: "Hook Demo", Slug: "hook-demo"},
			Digest:  wantDigest,
		},
	}

	// 1. --json without --yes must refuse when acknowledgements are present (no invisible prompt).
	var jsonOut bytes.Buffer
	err := runProjectImport(context.Background(), svc, bundleFile, projectImportOptions{
		JSONOut: true,
		IsTTY:   true,
		Yes:     false,
		In:      strings.NewReader("y\n"),
		Out:     &jsonOut,
	})
	if err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("expected --json refusal without --yes when acks present, got %v", err)
	}
	if svc.importCalls != 0 {
		t.Fatalf("expected 0 import calls on --json refusal, got %d", svc.importCalls)
	}

	// 2. Interactive TTY without --yes must display the full hook script and sha256 BEFORE the prompt.
	var ttyOut bytes.Buffer
	if err := runProjectImport(context.Background(), svc, bundleFile, projectImportOptions{
		IsTTY: true,
		Yes:   false,
		In:    strings.NewReader("y\n"),
		Out:   &ttyOut,
	}); err != nil {
		t.Fatalf("interactive import failed: %v", err)
	}
	printed := ttyOut.String()
	scriptIdx := strings.Index(printed, "echo visible-hook-body")
	shaIdx := strings.Index(printed, hookSHA)
	promptIdx := strings.Index(printed, "Acknowledge the executable/instruction content above")
	if scriptIdx < 0 || shaIdx < 0 || promptIdx < 0 {
		t.Fatalf("expected hook script, sha256, and explicit ack prompt in output, got:\n%s", printed)
	}
	if scriptIdx >= promptIdx || shaIdx >= promptIdx {
		t.Fatalf("expected hook script and sha256 to appear BEFORE the confirmation prompt, got:\n%s", printed)
	}
	if !svc.lastImport.AcknowledgeExecutableContent {
		t.Fatalf("expected AcknowledgeExecutableContent=true after interactive confirmation")
	}

	// 3. Interactive TTY answering "n" cancels without calling Import.
	prevCalls := svc.importCalls
	var cancelOut bytes.Buffer
	err = runProjectImport(context.Background(), svc, bundleFile, projectImportOptions{
		IsTTY: true,
		Yes:   false,
		In:    strings.NewReader("n\n"),
		Out:   &cancelOut,
	})
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("expected cancellation error, got %v", err)
	}
	if svc.importCalls != prevCalls {
		t.Fatalf("expected no Import call on cancel")
	}
}

func writeTestBundleArchiveAndDir(t *testing.T) (archivePath, dirPath, digest string) {
	t.Helper()
	root := t.TempDir()

	manifest := &projectbundle.Manifest{
		APIVersion: projectbundle.APIVersionV1Alpha1,
		Kind:       projectbundle.KindProjectTemplateBundle,
		Metadata: projectbundle.Metadata{
			Name:        "web-dev-team",
			DisplayName: "Web Dev Team",
			Version:     "1.2.0",
			Description: "Test bundle",
		},
		Templates: []projectbundle.TemplateEntry{
			{Slug: "coder", Name: "Coder", Path: "templates/coder"},
		},
	}
	files := []projectbundle.FileContent{
		{
			Path: "templates/coder/scion-agent.yaml",
			Data: []byte("harness: claude\n"),
			Mode: 0o644,
		},
	}

	var buf bytes.Buffer
	d, err := projectbundle.Write(&buf, manifest, files, projectbundle.WorkstationLimits())
	if err != nil {
		t.Fatalf("projectbundle.Write: %v", err)
	}

	archivePath = filepath.Join(root, "web-dev-team-1.2.0.scion-project.tgz")
	if err := os.WriteFile(archivePath, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write archive: %v", err)
	}

	// Create matching unpacked directory.
	dirPath = filepath.Join(root, "unpacked")
	yamlBytes, _, err := projectbundle.RenderManifestYAML(manifest, files, projectbundle.WorkstationLimits())
	if err != nil {
		t.Fatalf("RenderManifestYAML: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dirPath, "templates", "coder"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dirPath, projectbundle.ManifestFilename), yamlBytes, 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dirPath, "templates", "coder", "scion-agent.yaml"), files[0].Data, 0o644); err != nil {
		t.Fatalf("write template file: %v", err)
	}

	return archivePath, dirPath, d
}

func TestRunProjectBundleValidate_FileAndDir(t *testing.T) {
	archivePath, dirPath, wantDigest := writeTestBundleArchiveAndDir(t)

	// 1. Valid archive (text)
	var fileOut bytes.Buffer
	if err := runProjectBundleValidate(archivePath, false, &fileOut); err != nil {
		t.Fatalf("validate archive text: %v", err)
	}
	for _, want := range []string{"Valid project template bundle (file)", "scion.dev/v1alpha1", "web-dev-team", "1.2.0", wantDigest, "1 templates"} {
		if !strings.Contains(fileOut.String(), want) {
			t.Fatalf("expected %q in archive validate output, got:\n%s", want, fileOut.String())
		}
	}

	// 2. Valid archive (--json)
	var fileJSON bytes.Buffer
	if err := runProjectBundleValidate(archivePath, true, &fileJSON); err != nil {
		t.Fatalf("validate archive json: %v", err)
	}
	var gotFileRes bundleValidateResult
	if err := json.Unmarshal(fileJSON.Bytes(), &gotFileRes); err != nil {
		t.Fatalf("unmarshal archive validate json: %v", err)
	}
	if !gotFileRes.Valid || gotFileRes.Source != "file" || gotFileRes.Digest != wantDigest || gotFileRes.Manifest == nil || gotFileRes.Manifest.TemplateCount != 1 {
		t.Fatalf("unexpected archive validate json: %+v", gotFileRes)
	}

	// 3. Valid directory (text)
	var dirOut bytes.Buffer
	if err := runProjectBundleValidate(dirPath, false, &dirOut); err != nil {
		t.Fatalf("validate dir text: %v", err)
	}
	if !strings.Contains(dirOut.String(), "Valid project template bundle (directory)") || !strings.Contains(dirOut.String(), wantDigest) {
		t.Fatalf("unexpected dir validate output:\n%s", dirOut.String())
	}

	// 4. Valid directory (--json)
	var dirJSON bytes.Buffer
	if err := runProjectBundleValidate(dirPath, true, &dirJSON); err != nil {
		t.Fatalf("validate dir json: %v", err)
	}
	var gotDirRes bundleValidateResult
	if err := json.Unmarshal(dirJSON.Bytes(), &gotDirRes); err != nil {
		t.Fatalf("unmarshal dir validate json: %v", err)
	}
	if !gotDirRes.Valid || gotDirRes.Source != "directory" || gotDirRes.Digest != wantDigest {
		t.Fatalf("unexpected dir validate json: %+v", gotDirRes)
	}
}

func TestRunProjectBundleValidate_InvalidBundles(t *testing.T) {
	_, dirPath, _ := writeTestBundleArchiveAndDir(t)

	// Tamper with a file to trigger integrity mismatch.
	if err := os.WriteFile(filepath.Join(dirPath, "templates", "coder", "scion-agent.yaml"), []byte("harness: tampered\n"), 0o644); err != nil {
		t.Fatalf("tamper file: %v", err)
	}

	// Text mode returns error.
	var textOut bytes.Buffer
	if err := runProjectBundleValidate(dirPath, false, &textOut); err == nil {
		t.Fatal("expected error for tampered bundle directory")
	}

	// JSON mode writes valid=false + errorCode and returns jsonReportedError.
	var jsonOut bytes.Buffer
	err := runProjectBundleValidate(dirPath, true, &jsonOut)
	if err == nil || !isReportedInJSON(err) {
		t.Fatalf("expected jsonReportedError, got %v", err)
	}
	var gotRes bundleValidateResult
	if err := json.Unmarshal(jsonOut.Bytes(), &gotRes); err != nil {
		t.Fatalf("unmarshal invalid validate json: %v", err)
	}
	if gotRes.Valid || gotRes.ErrorCode != projectbundle.ErrCodeIntegrityMismatch {
		t.Fatalf("expected valid=false and %s, got %+v", projectbundle.ErrCodeIntegrityMismatch, gotRes)
	}

	// Non-existent path.
	var missingOut bytes.Buffer
	if err := runProjectBundleValidate(filepath.Join(t.TempDir(), "missing.tgz"), false, &missingOut); err == nil {
		t.Fatal("expected error for missing bundle path")
	}
}

func writeTestSourceAppDir(t *testing.T, manifestYAML string, extraFiles map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, projectbundle.ManifestFilename), []byte(manifestYAML), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	for rel, content := range extraFiles {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	return dir
}

func TestRunProjectBundleValidate_SourceMode_Valid(t *testing.T) {
	manifestYAML := `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: agent-team
  displayName: Agent Team
  version: "0.1.0"
  description: Source-mode Scion Application
application:
  mountName: agent-team
  path: false
  platforms:
    - linux/amd64
templates:
  - slug: developer
    path: templates/developer
  - slug: reviewer
    path: templates/reviewer
skills:
  - slug: code-review
`
	dir := writeTestSourceAppDir(t, manifestYAML, map[string]string{
		"templates/developer/scion-agent.yaml": "harness: claude\n",
		"templates/reviewer/scion-agent.yaml":  "harness: claude\n",
		"skills/code-review/SKILL.md":          "---\nname: code-review\n---\n# Code Review\n",
	})

	// 1. Text mode output.
	var textOut bytes.Buffer
	if err := runProjectBundleValidateWithOptions(dir, projectBundleValidateOptions{
		Source:  true,
		JSONOut: false,
		Out:     &textOut,
	}); err != nil {
		t.Fatalf("validate --source text: %v", err)
	}
	for _, want := range []string{
		"Valid project template bundle (source-directory)",
		"API Version: scion.dev/v1alpha2",
		"agent-team (Agent Team) v0.1.0",
		"Digest:      sha256:",
		"Application: mount /scion-volumes/agent-team, PATH disabled, platforms: linux/amd64",
		"2 templates",
		"1 skills",
		"3 files: 3 control-plane, 0 data-plane",
	} {
		if !strings.Contains(textOut.String(), want) {
			t.Fatalf("expected %q in --source text output, got:\n%s", want, textOut.String())
		}
	}

	// 2. JSON mode output (including explicit dataPlaneFileCount: 0 and pathEnabled: false).
	var jsonOut bytes.Buffer
	if err := runProjectBundleValidateWithOptions(dir, projectBundleValidateOptions{
		Source:  true,
		JSONOut: true,
		Out:     &jsonOut,
	}); err != nil {
		t.Fatalf("validate --source json: %v", err)
	}
	if !strings.Contains(jsonOut.String(), `"dataPlaneFileCount": 0`) {
		t.Fatalf("expected explicit dataPlaneFileCount: 0 in JSON output, got:\n%s", jsonOut.String())
	}
	var got bundleValidateResult
	if err := json.Unmarshal(jsonOut.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal --source json: %v\n%s", err, jsonOut.String())
	}
	if !got.Valid || got.Source != "source-directory" || !strings.HasPrefix(got.Digest, "sha256:") {
		t.Fatalf("unexpected --source json envelope: %+v", got)
	}
	if got.Manifest == nil {
		t.Fatal("expected non-nil manifest summary")
	}
	if got.Manifest.APIVersion != projectbundle.APIVersionV1Alpha2 ||
		got.Manifest.TemplateCount != 2 ||
		got.Manifest.SkillCount != 1 ||
		got.Manifest.FileCount != 3 {
		t.Fatalf("unexpected --source manifest counts: %+v", got.Manifest)
	}
	if got.Manifest.ControlPlaneFileCount == nil || *got.Manifest.ControlPlaneFileCount != 3 ||
		got.Manifest.DataPlaneFileCount == nil || *got.Manifest.DataPlaneFileCount != 0 {
		t.Fatalf("unexpected cp/dp counts: cp=%v dp=%v", got.Manifest.ControlPlaneFileCount, got.Manifest.DataPlaneFileCount)
	}
	if got.Manifest.Application == nil ||
		got.Manifest.Application.MountName != "agent-team" ||
		got.Manifest.Application.PathEnabled ||
		!slices.Equal(got.Manifest.Application.Platforms, []string{"linux/amd64"}) {
		t.Fatalf("unexpected application summary: %+v", got.Manifest.Application)
	}

	// 3. Data-plane files + default path: true + Cobra --source flag end-to-end.
	dpDir := writeTestSourceAppDir(t, `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: cli-app
  version: "1.0.0"
application: {}
templates:
  - slug: coder
    path: templates/coder
`, map[string]string{
		"templates/coder/scion-agent.yaml": "harness: claude\n",
		"bin/hello":                        "#!/bin/sh\necho hi\n",
	})

	origFormat := outputFormat
	origJSON := outputJSONFlag
	origSource := validateBundleSource
	t.Cleanup(func() {
		rootCmd.SetArgs(nil)
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
		outputFormat = origFormat
		outputJSONFlag = origJSON
		validateBundleSource = origSource
		_ = projectBundleValidateCmd.Flags().Set("json", "false")
		_ = projectBundleValidateCmd.Flags().Set("source", "false")
	})

	var cobraOut, cobraErr bytes.Buffer
	outputFormat = ""
	outputJSONFlag = false
	validateBundleSource = false
	rootCmd.SetOut(&cobraOut)
	rootCmd.SetErr(&cobraErr)
	rootCmd.SetArgs([]string{"project", "bundle", "validate", "--source", "--json", dpDir})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("cobra Execute 'project bundle validate --source --json' failed: %v (stderr: %s)", err, cobraErr.String())
	}
	var gotDP bundleValidateResult
	if err := json.Unmarshal(cobraOut.Bytes(), &gotDP); err != nil {
		t.Fatalf("unmarshal cobra --source json: %v\n%s", err, cobraOut.String())
	}
	if !gotDP.Valid || gotDP.Source != "source-directory" ||
		gotDP.Manifest == nil ||
		gotDP.Manifest.ControlPlaneFileCount == nil || *gotDP.Manifest.ControlPlaneFileCount != 1 ||
		gotDP.Manifest.DataPlaneFileCount == nil || *gotDP.Manifest.DataPlaneFileCount != 1 ||
		gotDP.Manifest.Application == nil ||
		gotDP.Manifest.Application.MountName != "cli-app" ||
		!gotDP.Manifest.Application.PathEnabled {
		t.Fatalf("unexpected cobra --source json result: %+v", gotDP)
	}
}

func TestRunProjectBundleValidate_SourceMode_Invalid(t *testing.T) {
	baseManifest := `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: bad-app
  version: "0.1.0"
application:
  mountName: bad-app
  path: false
templates:
  - slug: coder
    path: templates/coder
`

	assertSourceFails := func(t *testing.T, target, wantCode, wantSubstr string) {
		t.Helper()
		var textOut bytes.Buffer
		textErr := runProjectBundleValidateWithOptions(target, projectBundleValidateOptions{
			Source:  true,
			JSONOut: false,
			Out:     &textOut,
		})
		if textErr == nil {
			t.Fatalf("expected text-mode error containing %q, got nil", wantSubstr)
		}
		if wantSubstr != "" && !strings.Contains(textErr.Error(), wantSubstr) {
			t.Fatalf("expected text error containing %q, got %q", wantSubstr, textErr.Error())
		}

		var jsonOut bytes.Buffer
		jsonErr := runProjectBundleValidateWithOptions(target, projectBundleValidateOptions{
			Source:  true,
			JSONOut: true,
			Out:     &jsonOut,
		})
		if jsonErr == nil || !isReportedInJSON(jsonErr) {
			t.Fatalf("expected jsonReportedError, got %v", jsonErr)
		}
		var res bundleValidateResult
		if err := json.Unmarshal(jsonOut.Bytes(), &res); err != nil {
			t.Fatalf("unmarshal error json: %v\n%s", err, jsonOut.String())
		}
		if res.Valid || res.ErrorCode != wantCode {
			t.Fatalf("expected valid=false and errorCode=%q, got %+v", wantCode, res)
		}
	}

	t.Run("symlink in tree", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation requires elevated privileges on Windows")
		}
		dir := writeTestSourceAppDir(t, baseManifest, map[string]string{
			"templates/coder/scion-agent.yaml": "harness: claude\n",
		})
		if err := os.Symlink("/nonexistent/target", filepath.Join(dir, "dangling-link")); err != nil {
			t.Fatalf("create symlink: %v", err)
		}
		assertSourceFails(t, dir, projectbundle.ErrCodeInvalidBundle, "symlink")
	})

	t.Run("files index present in manifest", func(t *testing.T) {
		manifestWithFiles := baseManifest + `files:
  - path: templates/coder/scion-agent.yaml
    sha256: "0000000000000000000000000000000000000000000000000000000000000000"
    size: 16
    mode: "0644"
`
		dir := writeTestSourceAppDir(t, manifestWithFiles, map[string]string{
			"templates/coder/scion-agent.yaml": "harness: claude\n",
		})
		assertSourceFails(t, dir, projectbundle.ErrCodeInvalidBundle, "files index is forbidden in source mode")
	})

	t.Run("application section with v1alpha1", func(t *testing.T) {
		v1Manifest := strings.Replace(baseManifest, "scion.dev/v1alpha2", "scion.dev/v1alpha1", 1)
		dir := writeTestSourceAppDir(t, v1Manifest, map[string]string{
			"templates/coder/scion-agent.yaml": "harness: claude\n",
		})
		assertSourceFails(t, dir, projectbundle.ErrCodeInvalidBundle, "application section requires apiVersion")
	})

	t.Run("skill lacking both front-matter version and metadata.version", func(t *testing.T) {
		noVerManifest := `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: no-ver-app
application:
  mountName: no-ver-app
  path: false
skills:
  - slug: my-skill
`
		dir := writeTestSourceAppDir(t, noVerManifest, map[string]string{
			"skills/my-skill/SKILL.md": "---\nname: my-skill\n---\n# Skill without version\n",
		})
		assertSourceFails(t, dir, projectbundle.ErrCodeInvalidBundle, "has no version")
	})

	t.Run("file path passed to --source", func(t *testing.T) {
		archivePath, _, _ := writeTestBundleArchiveAndDir(t)
		assertSourceFails(t, archivePath, projectbundle.ErrCodeInvalidBundle, "--source requires a directory path")
	})
}

func TestProjectBundleCommands_CobraJSONFlagParsing(t *testing.T) {
	archivePath, _, wantDigest := writeTestBundleArchiveAndDir(t)

	// Restore global cobra/flag state after executing through rootCmd.
	origFormat := outputFormat
	origExportJSON := outputJSONFlag
	origImportJSON := outputJSONFlag
	origValidateJSON := outputJSONFlag
	origExportList := exportProjectList
	origImportDryRun := importProjectDryRun
	t.Cleanup(func() {
		rootCmd.SetArgs(nil)
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
		outputFormat = origFormat
		outputJSONFlag = origExportJSON
		outputJSONFlag = origImportJSON
		outputJSONFlag = origValidateJSON
		exportProjectList = origExportList
		importProjectDryRun = origImportDryRun
		_ = projectExportCmd.Flags().Set("json", "false")
		_ = projectExportCmd.Flags().Set("list", "false")
		_ = projectImportCmd.Flags().Set("json", "false")
		_ = projectImportCmd.Flags().Set("dry-run", "false")
		_ = projectBundleValidateCmd.Flags().Set("json", "false")
	})

	// 1. scion project bundle validate <archive> --json executes end-to-end through Cobra.
	var validateOut, validateErr bytes.Buffer
	outputFormat = ""
	outputJSONFlag = false
	rootCmd.SetOut(&validateOut)
	rootCmd.SetErr(&validateErr)
	rootCmd.SetArgs([]string{"project", "bundle", "validate", archivePath, "--json"})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("cobra Execute 'project bundle validate --json' failed: %v (stderr: %s)", err, validateErr.String())
	}
	if !outputJSONFlag {
		t.Fatal("expected outputJSONFlag=true after cobra flag parsing")
	}
	var gotValidate bundleValidateResult
	if err := json.Unmarshal(validateOut.Bytes(), &gotValidate); err != nil {
		t.Fatalf("expected valid JSON from cobra 'project bundle validate --json', got err=%v\nstdout:\n%s", err, validateOut.String())
	}
	if !gotValidate.Valid || gotValidate.Digest != wantDigest {
		t.Fatalf("unexpected validate JSON result: %+v", gotValidate)
	}

	// 2. scion project export <project> --list --json parses --json via Cobra without "unknown flag".
	var exportOut, exportErr bytes.Buffer
	outputJSONFlag = false
	exportProjectList = false
	rootCmd.SetOut(&exportOut)
	rootCmd.SetErr(&exportErr)
	rootCmd.SetArgs([]string{"project", "export", "demo-proj", "--list", "--json", "--help"})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("cobra Execute 'project export --list --json --help' failed: %v", err)
	}
	if !outputJSONFlag || !exportProjectList {
		t.Fatalf("expected outputJSONFlag=true and exportProjectList=true after cobra parse, got json=%v list=%v", outputJSONFlag, exportProjectList)
	}

	// 3. scion project import <file> --dry-run --json parses --json via Cobra without "unknown flag".
	var importOut, importErr bytes.Buffer
	outputJSONFlag = false
	importProjectDryRun = false
	rootCmd.SetOut(&importOut)
	rootCmd.SetErr(&importErr)
	rootCmd.SetArgs([]string{"project", "import", archivePath, "--dry-run", "--json", "--help"})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("cobra Execute 'project import --dry-run --json --help' failed: %v", err)
	}
	if !outputJSONFlag || !importProjectDryRun {
		t.Fatalf("expected outputJSONFlag=true and importProjectDryRun=true after cobra parse, got json=%v dryRun=%v", outputJSONFlag, importProjectDryRun)
	}
}

func TestRunProjectImport_EscapesTerminalControlChars(t *testing.T) {
	dir := t.TempDir()
	bundleFile := filepath.Join(dir, "evil.scion-project.tgz")
	if err := os.WriteFile(bundleFile, []byte("tgz-payload"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	wantDigest := "sha256:abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	// Malicious hook script combining CR, CSI, OSC, and C1 (U+009B) plus legitimate \t and \n.
	evilScript := "#!/bin/sh\n\techo legit\nmalicious\recho safe\n\x1b[1A\x1b[2K\x1b]0;spoof\x07\u009b2K\n"
	evilTitle := "Pre-start\r\x1b[2K\x1b]0;title\x07\u009b1A"
	evilDesc := "desc\r\x1b[31mred\x1b]8;;https://evil\x1b\\\u009b0m"

	svc := &fakeBundleProjectsService{
		plan: &hubclient.ImportProjectBundlePlan{
			Digest: wantDigest,
			Name:   "Demo",
			Slug:   "demo",
			Manifest: hubclient.ImportProjectBundleManifestSummary{
				Name: "evil-bundle",
			},
			Acknowledgements: []hubclient.ImportProjectBundleAcknowledgement{
				{
					ItemID:      "hook/setup",
					Kind:        "pre_start_hook",
					Title:       evilTitle,
					Description: evilDesc,
					Script:      evilScript,
					SHA256:      "deadbeef",
				},
			},
			Checklist: []hubclient.ImportProjectBundleChecklistItem{
				{
					Kind:        "secret",
					Key:         "TOKEN",
					Description: "secret\r\x1b[2K\u009b2K",
				},
			},
			Warnings: []string{"warn\r\x1b[1A\x1b]0;w\x07\u009b2K"},
		},
		importResp: &hubclient.ImportProjectBundleResponse{
			Project: &hubclient.Project{ID: "p-evil", Name: "Demo", Slug: "demo"},
			Digest:  wantDigest,
		},
	}

	var out bytes.Buffer
	if err := runProjectImport(context.Background(), svc, bundleFile, projectImportOptions{
		IsTTY: true,
		Yes:   false,
		In:    strings.NewReader("n\n"),
		Out:   &out,
	}); err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("expected cancelled error, got %v", err)
	}

	printed := out.String()

	// Raw terminal control characters must never reach the output stream.
	for _, forbidden := range []struct {
		name string
		raw  string
	}{
		{"CR", "\r"},
		{"ESC", "\x1b"},
		{"BEL", "\x07"},
		{"C1 CSI (U+009B)", "\u009b"},
	} {
		if strings.Contains(printed, forbidden.raw) {
			t.Errorf("output must not contain raw %s, got:\n%q", forbidden.name, printed)
		}
	}

	// Escaped representations and legitimate \t / \n in the hook script must appear.
	for _, want := range []string{
		"\techo legit\n",
		`malicious\recho safe`,
		`\x1b[1A\x1b[2K`,
		`\x1b]0;spoof\x07`,
		`\x9b2K`,
		`Pre-start\r\x1b[2K\x1b]0;title\x07\x9b1A`,
		`desc\r\x1b[31mred\x1b]8;;https://evil\x1b\\x9b0m`,
		`secret\r\x1b[2K\x9b2K`,
		`warn\r\x1b[1A\x1b]0;w\x07\x9b2K`,
		"Warning: hook script contains terminal control characters",
	} {
		if !strings.Contains(printed, want) {
			t.Errorf("expected %q in sanitized output, got:\n%s", want, printed)
		}
	}

	// Control-char warning must appear before the confirmation prompt.
	warnIdx := strings.Index(printed, "Warning: hook script contains terminal control characters")
	promptIdx := strings.Index(printed, "Acknowledge the executable/instruction content above")
	if warnIdx < 0 || promptIdx < 0 || warnIdx >= promptIdx {
		t.Fatalf("expected control-character warning before prompt, got:\n%s", printed)
	}

	// Clean hook script (with \n and \t only) must not emit the control-character warning.
	var cleanOut bytes.Buffer
	printImportPlan(&cleanOut, &hubclient.ImportProjectBundlePlan{
		Digest: wantDigest,
		Name:   "Clean",
		Slug:   "clean",
		Manifest: hubclient.ImportProjectBundleManifestSummary{
			Name: "clean-bundle",
		},
		Acknowledgements: []hubclient.ImportProjectBundleAcknowledgement{
			{
				ItemID: "hook/setup",
				Kind:   "pre_start_hook",
				Title:  "Setup",
				Script: "#!/bin/sh\n\techo clean\n",
			},
		},
	})
	if strings.Contains(cleanOut.String(), "terminal control characters") {
		t.Fatalf("did not expect control-character warning for clean script, got:\n%s", cleanOut.String())
	}
}

func TestRunProjectBundleValidate_EscapesTerminalControlChars(t *testing.T) {
	root := t.TempDir()
	manifest := &projectbundle.Manifest{
		APIVersion: projectbundle.APIVersionV1Alpha1,
		Kind:       projectbundle.KindProjectTemplateBundle,
		Metadata: projectbundle.Metadata{
			Name:        "evil-validate",
			DisplayName: "Team\r\x1b[2K\x1b]52;c;cHduZWQ=\x07\x7f\u009b2K",
			Version:     "1.0.0",
			Description: "Desc\x1b[8mhidden\r\x1b[2K\u009b0m\x7f",
		},
		Templates: []projectbundle.TemplateEntry{
			{Slug: "coder", Name: "Coder", Path: "templates/coder"},
		},
	}
	files := []projectbundle.FileContent{
		{
			Path: "templates/coder/scion-agent.yaml",
			Data: []byte("harness: claude\n"),
			Mode: 0o644,
		},
	}

	var buf bytes.Buffer
	wantDigest, err := projectbundle.Write(&buf, manifest, files, projectbundle.WorkstationLimits())
	if err != nil {
		t.Fatalf("projectbundle.Write: %v", err)
	}
	archivePath := filepath.Join(root, "evil-validate.scion-project.tgz")
	if err := os.WriteFile(archivePath, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write archive: %v", err)
	}

	var out bytes.Buffer
	if err := runProjectBundleValidate(archivePath, false, &out); err != nil {
		t.Fatalf("runProjectBundleValidate: %v", err)
	}
	printed := out.String()

	for _, forbidden := range []struct {
		name string
		raw  string
	}{
		{"CR", "\r"},
		{"ESC", "\x1b"},
		{"BEL", "\x07"},
		{"DEL", "\x7f"},
		{"C1 CSI (U+009B)", "\u009b"},
	} {
		if strings.Contains(printed, forbidden.raw) {
			t.Errorf("validate output must not contain raw %s, got:\n%q", forbidden.name, printed)
		}
	}

	for _, want := range []string{
		`Team\r\x1b[2K\x1b]52;c;cHduZWQ=\x07\x7f\x9b2K`,
		`Desc\x1b[8mhidden\r\x1b[2K\x9b0m\x7f`,
		"Digest:      " + wantDigest,
	} {
		if !strings.Contains(printed, want) {
			t.Errorf("expected %q in sanitized validate output, got:\n%s", want, printed)
		}
	}

	// Error path: unlisted file whose filename contains ESC, BEL, and C1 (U+009B)
	// must be escaped in text-mode err.Error() while preserving errors.As(*projectbundle.Error).
	if runtime.GOOS != "windows" {
		_, dirPath, _ := writeTestBundleArchiveAndDir(t)
		evilFilename := "unlisted-\x1b[8m-\x1b]52;c;cHduZWQ=\x07-\u009b2K.txt"
		if err := os.WriteFile(filepath.Join(dirPath, evilFilename), []byte("bad"), 0o644); err != nil {
			t.Fatalf("write evil unlisted file: %v", err)
		}

		var errOut bytes.Buffer
		err := runProjectBundleValidate(dirPath, false, &errOut)
		if err == nil {
			t.Fatal("expected integrity mismatch error for unlisted file")
		}
		errMsg := err.Error()
		for _, forbidden := range []struct {
			name string
			raw  string
		}{
			{"ESC", "\x1b"},
			{"BEL", "\x07"},
			{"C1 CSI (U+009B)", "\u009b"},
		} {
			if strings.Contains(errMsg, forbidden.raw) {
				t.Errorf("error string must not contain raw %s, got: %q", forbidden.name, errMsg)
			}
		}
		for _, want := range []string{
			projectbundle.ErrCodeIntegrityMismatch,
			`\x1b[8m`,
			`\x1b]52;c;cHduZWQ=\x07`,
			`\x9b2K`,
		} {
			if !strings.Contains(errMsg, want) {
				t.Errorf("expected %q in sanitized error string, got: %q", want, errMsg)
			}
		}
		var bErr *projectbundle.Error
		if !errors.As(err, &bErr) || bErr.Code != projectbundle.ErrCodeIntegrityMismatch {
			t.Fatalf("expected Unwrap to preserve *projectbundle.Error with %s, got %v", projectbundle.ErrCodeIntegrityMismatch, err)
		}
	}
}

func TestProjectImport_RemoteURL_PinsDigestAndSourceCommit(t *testing.T) {
	const (
		remoteURL  = "https://github.com/acme/bundles/tree/main/web-team"
		wantDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		wantCommit = "1111111111111111111111111111111111111111"
	)

	fake := &fakeBundleProjectsService{
		plan: &hubclient.ImportProjectBundlePlan{
			Digest:       wantDigest,
			SourceCommit: wantCommit,
			Name:         "Web Team",
			Slug:         "web-team",
			Manifest:     hubclient.ImportProjectBundleManifestSummary{Name: "web-team", Version: "1.0.0"},
			Items:        []hubclient.ImportProjectBundleItem{{ID: "template/coder", Kind: "template", Slug: "coder", FileCount: 2}},
		},
		importResp: &hubclient.ImportProjectBundleResponse{
			Project:      &hubclient.Project{ID: "proj-remote", Name: "Web Team", Slug: "web-team"},
			Digest:       wantDigest,
			SourceCommit: wantCommit,
		},
	}

	var out bytes.Buffer
	err := runProjectImport(context.Background(), fake, remoteURL, projectImportOptions{
		Yes: true,
		Out: &out,
	})
	if err != nil {
		t.Fatalf("runProjectImport(remoteURL): %v", err)
	}

	if len(fake.dryRunReqs) != 1 {
		t.Fatalf("expected 1 dry-run request, got %d", len(fake.dryRunReqs))
	}
	if fake.dryRunReqs[0].SourceURL != remoteURL {
		t.Errorf("dry-run SourceURL = %q, want %q", fake.dryRunReqs[0].SourceURL, remoteURL)
	}
	if fake.dryRunReaders[0] {
		t.Error("expected nil bundle reader for remote URL dry-run")
	}

	if fake.importCalls != 1 {
		t.Fatalf("expected 1 import call, got %d", fake.importCalls)
	}
	if fake.importReader {
		t.Error("expected nil bundle reader for remote URL apply")
	}
	if fake.lastImport.SourceURL != remoteURL {
		t.Errorf("apply SourceURL = %q, want %q", fake.lastImport.SourceURL, remoteURL)
	}
	if fake.lastImport.ExpectedDigest != wantDigest {
		t.Errorf("apply ExpectedDigest = %q, want %q", fake.lastImport.ExpectedDigest, wantDigest)
	}
	if fake.lastImport.ExpectedSourceCommit != wantCommit {
		t.Errorf("apply ExpectedSourceCommit = %q, want %q", fake.lastImport.ExpectedSourceCommit, wantCommit)
	}
	if !strings.Contains(out.String(), "Source commit: "+wantCommit) {
		t.Errorf("expected Source commit in output, got:\n%s", out.String())
	}
}

func TestProjectImport_RemoteURL_DryRunConflictAndErrors(t *testing.T) {
	const (
		remoteURL  = "https://gitlab.com/acme/bundles/-/tree/main/web-team"
		wantDigest = "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
		wantCommit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	)

	t.Run("dry-run only with --json", func(t *testing.T) {
		fake := &fakeBundleProjectsService{
			plan: &hubclient.ImportProjectBundlePlan{
				Digest:       wantDigest,
				SourceCommit: wantCommit,
				Name:         "Web Team",
				Slug:         "web-team",
			},
		}
		var out bytes.Buffer
		err := runProjectImport(context.Background(), fake, remoteURL, projectImportOptions{
			DryRun:  true,
			JSONOut: true,
			Out:     &out,
		})
		if err != nil {
			t.Fatalf("runProjectImport(dry-run): %v", err)
		}
		if fake.importCalls != 0 {
			t.Fatalf("expected 0 import calls on --dry-run, got %d", fake.importCalls)
		}
		var got hubclient.ImportProjectBundlePlan
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal dry-run JSON: %v", err)
		}
		if got.SourceCommit != wantCommit || got.Digest != wantDigest {
			t.Fatalf("unexpected JSON plan: %+v", got)
		}
	})

	t.Run("conflict rename retries remote dry-run and pins commit on apply", func(t *testing.T) {
		fake := &fakeBundleProjectsService{
			dryRunFn: func(req hubclient.ImportProjectBundleRequest) (*hubclient.ImportProjectBundlePlan, error) {
				p := &hubclient.ImportProjectBundlePlan{
					Digest:       wantDigest,
					SourceCommit: wantCommit,
					Name:         "Web Team",
					Slug:         "web-team",
				}
				if req.Resolutions["template/default"] == "" {
					p.Conflicts = []hubclient.ImportProjectBundleConflict{
						{ItemID: "template/default", Kind: "template", Slug: "default", Reason: "shadows global"},
					}
				}
				return p, nil
			},
			importResp: &hubclient.ImportProjectBundleResponse{
				Project:      &hubclient.Project{ID: "proj-gl", Name: "Web Team", Slug: "web-team"},
				Digest:       wantDigest,
				SourceCommit: wantCommit,
			},
		}
		var out bytes.Buffer
		err := runProjectImport(context.Background(), fake, remoteURL, projectImportOptions{
			OnConflict: "rename",
			Yes:        true,
			Out:        &out,
		})
		if err != nil {
			t.Fatalf("runProjectImport(rename): %v", err)
		}
		if len(fake.dryRunReqs) != 2 {
			t.Fatalf("expected 2 dry-run calls, got %d", len(fake.dryRunReqs))
		}
		for i, hasReader := range fake.dryRunReaders {
			if hasReader {
				t.Errorf("dry-run[%d] unexpectedly passed non-nil reader for remote URL", i)
			}
		}
		if fake.lastImport.ExpectedSourceCommit != wantCommit {
			t.Errorf("ExpectedSourceCommit = %q, want %q", fake.lastImport.ExpectedSourceCommit, wantCommit)
		}
		if fake.lastImport.Resolutions["template/default"] != "rename:default-2" {
			t.Errorf("unexpected resolutions: %+v", fake.lastImport.Resolutions)
		}
	})

	t.Run("dry-run error surfaces cleanly", func(t *testing.T) {
		fake := &fakeBundleProjectsService{
			dryRunFn: func(req hubclient.ImportProjectBundleRequest) (*hubclient.ImportProjectBundlePlan, error) {
				return nil, errors.New("import source host is not allowed")
			},
		}
		var out bytes.Buffer
		err := runProjectImport(context.Background(), fake, "https://evil.example.com/bundle.tgz", projectImportOptions{
			Yes: true,
			Out: &out,
		})
		if err == nil || !strings.Contains(err.Error(), "import source host is not allowed") {
			t.Fatalf("expected dry-run error, got: %v", err)
		}
		if fake.importCalls != 0 {
			t.Fatalf("expected 0 import calls after dry-run failure, got %d", fake.importCalls)
		}
	})

	t.Run("apply error surfaces cleanly", func(t *testing.T) {
		fake := &fakeBundleProjectsService{
			plan: &hubclient.ImportProjectBundlePlan{
				Digest:       wantDigest,
				SourceCommit: wantCommit,
				Name:         "Web Team",
				Slug:         "web-team",
			},
			importErr: errors.New("Remote source commit does not match expectedSourceCommit"),
		}
		var out bytes.Buffer
		err := runProjectImport(context.Background(), fake, remoteURL, projectImportOptions{
			Yes: true,
			Out: &out,
		})
		if err == nil || !strings.Contains(err.Error(), "expectedSourceCommit") {
			t.Fatalf("expected apply error, got: %v", err)
		}
	})

	t.Run("terminal control chars in SourceCommit are escaped", func(t *testing.T) {
		var out bytes.Buffer
		printImportPlan(&out, &hubclient.ImportProjectBundlePlan{
			Digest:       wantDigest,
			SourceCommit: "abc\x1b[31m123\r\u009b2K",
			Name:         "Safe",
			Slug:         "safe",
			Manifest:     hubclient.ImportProjectBundleManifestSummary{Name: "safe"},
		})
		printed := out.String()
		if strings.Contains(printed, "\x1b") || strings.Contains(printed, "\r") || strings.Contains(printed, "\u009b") {
			t.Fatalf("raw control characters leaked in printImportPlan: %q", printed)
		}
		if !strings.Contains(printed, `abc\x1b[31m123\r\x9b2K`) {
			t.Fatalf("expected escaped SourceCommit, got:\n%s", printed)
		}
	})
}

func TestRunProjectBundleValidate_SourceMode_TemplateURIs(t *testing.T) {
	writeSourceTree := func(t *testing.T, manifest string, files map[string]string) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, projectbundle.ManifestFilename), []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
		for rel, content := range files {
			full := filepath.Join(dir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}

	t.Run("valid mixed path gh and https template uris offline", func(t *testing.T) {
		dir := writeSourceTree(t, `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: uri-validate-app
  version: 1.0.0
application:
  mountName: uri-validate-app
templates:
  - slug: local-dev
    path: templates/local-dev
  - slug: ext-reviewer
    uri: gh://acme/shared/templates/reviewer@v1
  - slug: ext-auditor
    uri: https://github.com/acme/shared/tree/main/templates/auditor
`, map[string]string{
			"templates/local-dev/scion-agent.yaml": "harness: claude\n",
		})

		// Human-readable output
		var textOut bytes.Buffer
		if err := runProjectBundleValidateWithOptions(dir, projectBundleValidateOptions{
			Source:  true,
			JSONOut: false,
			Out:     &textOut,
		}); err != nil {
			t.Fatalf("runProjectBundleValidateWithOptions(text): %v", err)
		}
		if !strings.Contains(textOut.String(), "3 templates") {
			t.Fatalf("expected 3 templates in text output, got:\n%s", textOut.String())
		}

		// JSON output
		var jsonOut bytes.Buffer
		if err := runProjectBundleValidateWithOptions(dir, projectBundleValidateOptions{
			Source:  true,
			JSONOut: true,
			Out:     &jsonOut,
		}); err != nil {
			t.Fatalf("runProjectBundleValidateWithOptions(json): %v", err)
		}
		var res bundleValidateResult
		if err := json.Unmarshal(jsonOut.Bytes(), &res); err != nil {
			t.Fatalf("unmarshal json result: %v\nraw: %s", err, jsonOut.String())
		}
		if !res.Valid || res.Source != "source-directory" || res.Manifest == nil {
			t.Fatalf("unexpected json result: %+v", res)
		}
		if res.Manifest.TemplateCount != 3 {
			t.Errorf("TemplateCount = %d, want 3", res.Manifest.TemplateCount)
		}
		if res.Manifest.ControlPlaneFileCount == nil || *res.Manifest.ControlPlaneFileCount != 1 {
			t.Errorf("ControlPlaneFileCount = %v, want 1", res.Manifest.ControlPlaneFileCount)
		}
	})

	t.Run("rejects query token without echoing secret", func(t *testing.T) {
		dir := writeSourceTree(t, `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: uri-secret-app
templates:
  - slug: ext-reviewer
    uri: gh://acme/shared/templates/reviewer?token=TOP_SECRET_PAT
`, nil)

		var jsonOut bytes.Buffer
		err := runProjectBundleValidateWithOptions(dir, projectBundleValidateOptions{
			Source:  true,
			JSONOut: true,
			Out:     &jsonOut,
		})
		if err == nil {
			t.Fatal("expected error for ?token= in template uri")
		}
		if strings.Contains(jsonOut.String(), "TOP_SECRET_PAT") || strings.Contains(err.Error(), "TOP_SECRET_PAT") {
			t.Fatalf("secret leaked in validation output: json=%q err=%q", jsonOut.String(), err.Error())
		}
		var res bundleValidateResult
		if uErr := json.Unmarshal(jsonOut.Bytes(), &res); uErr != nil {
			t.Fatalf("unmarshal json error: %v", uErr)
		}
		if res.Valid || res.ErrorCode != projectbundle.ErrCodeInvalidBundle {
			t.Fatalf("unexpected json error result: %+v", res)
		}
	})

	t.Run("rejects local directory conflict with uri", func(t *testing.T) {
		dir := writeSourceTree(t, `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: uri-conflict-app
templates:
  - slug: ext-reviewer
    uri: gh://acme/shared/templates/reviewer@v1
`, map[string]string{
			"templates/ext-reviewer/scion-agent.yaml": "harness: claude\n",
		})

		var jsonOut bytes.Buffer
		err := runProjectBundleValidateWithOptions(dir, projectBundleValidateOptions{
			Source:  true,
			JSONOut: true,
			Out:     &jsonOut,
		})
		if err == nil {
			t.Fatal("expected error for local directory conflict with uri")
		}
		var res bundleValidateResult
		if uErr := json.Unmarshal(jsonOut.Bytes(), &res); uErr != nil {
			t.Fatalf("unmarshal json error: %v", uErr)
		}
		if res.Valid || res.ErrorCode != projectbundle.ErrCodeInvalidBundle || !strings.Contains(res.Error, "local directory templates/ext-reviewer/ also exists") {
			t.Fatalf("unexpected json error result: %+v", res)
		}
	})
}
