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
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

type fakeBundleProjectsService struct {
	hubclient.ProjectService
	exportResult *hubclient.ExportProjectBundleResult
	plan         *hubclient.ImportProjectBundlePlan
	importResp   *hubclient.ImportProjectBundleResponse
	lastImport   hubclient.ImportProjectBundleRequest
	importCalls  int
}

func (f *fakeBundleProjectsService) Export(_ context.Context, _ string, _ *hubclient.ExportProjectBundleRequest) (*hubclient.ExportProjectBundleResult, error) {
	return f.exportResult, nil
}

func (f *fakeBundleProjectsService) ImportDryRun(_ context.Context, _ hubclient.ImportProjectBundleRequest, _ io.Reader) (*hubclient.ImportProjectBundlePlan, error) {
	return f.plan, nil
}

func (f *fakeBundleProjectsService) Import(_ context.Context, req hubclient.ImportProjectBundleRequest, _ io.Reader) (*hubclient.ImportProjectBundleResponse, error) {
	f.lastImport = req
	f.importCalls++
	return f.importResp, nil
}

func TestProjectBundleCommands_Gates(t *testing.T) {
	if agentAllowed["project.export"] {
		t.Error("project.export must be human-only (absent from agentAllowed)")
	}
	if agentAllowed["project.import"] {
		t.Error("project.import must be human-only (absent from agentAllowed)")
	}
	if !windowsAllowed["project.export"] {
		t.Error("project.export must be listed in windowsAllowed")
	}
	if !windowsAllowed["project.import"] {
		t.Error("project.import must be listed in windowsAllowed")
	}
}

func TestRunProjectExport_WritesPrivateFile(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "out.scion-project.tgz")

	svc := &fakeBundleProjectsService{
		exportResult: &hubclient.ExportProjectBundleResult{
			Data:     []byte("tgz-payload"),
			Digest:   "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			Filename: "demo.scion-project.tgz",
		},
	}

	err := runProjectExport(context.Background(), svc, &hubclient.Project{
		ID:   "p1",
		Name: "Demo",
		Slug: "demo",
	}, outPath, false)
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
				Name: "demo",
			},
			Items: []hubclient.ImportProjectBundleItem{
				{ID: "template/coder", Kind: "template", Slug: "coder", FileCount: 2},
			},
		},
		importResp: &hubclient.ImportProjectBundleResponse{
			Project: &hubclient.Project{ID: "p2", Name: "Demo", Slug: "demo"},
			Digest:  wantDigest,
		},
	}

	// 1. --dry-run does not call Import.
	var out bytes.Buffer
	if err := runProjectImport(context.Background(), svc, bundleFile, projectImportOptions{
		DryRun: true,
		Out:    &out,
	}); err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if svc.importCalls != 0 {
		t.Fatalf("expected 0 import calls on dry-run, got %d", svc.importCalls)
	}

	// 2. Non-TTY without --yes fails.
	err := runProjectImport(context.Background(), svc, bundleFile, projectImportOptions{
		IsTTY: false,
		Yes:   false,
		In:    strings.NewReader(""),
		Out:   &out,
	})
	if err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("expected non-interactive --yes refusal, got %v", err)
	}

	// 3. --yes pins expectedDigest and succeeds.
	if err := runProjectImport(context.Background(), svc, bundleFile, projectImportOptions{
		Yes: true,
		Out: &out,
	}); err != nil {
		t.Fatalf("import with --yes failed: %v", err)
	}
	if svc.importCalls != 1 {
		t.Fatalf("expected 1 import call, got %d", svc.importCalls)
	}
	if svc.lastImport.ExpectedDigest != wantDigest {
		t.Fatalf("expectedDigest = %q, want %q", svc.lastImport.ExpectedDigest, wantDigest)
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
}
