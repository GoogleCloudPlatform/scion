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

//go:build linux

package migrate

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
)

func TestSharedDirs_DeferBoundDirAndWriteLog(t *testing.T) {
	share := t.TempDir()
	globalDir := t.TempDir()
	projectID := "0f9e8d7c-1111-2222-3333-444455556666"
	slug := "web"

	sdRoot := filepath.Join(globalDir, projectkeys.ProjectConfigsDir, projectfs.LocalConfigDirName(slug, projectID), "shared-dirs")
	for rel, body := range map[string]string{
		"scratchpad/notes.txt": "bound content",
		"data/items.txt":       "unbound content",
	} {
		full := filepath.Join(sdRoot, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	layout := projectfs.Layout{Backend: projectfs.BackendNFS, HostBase: share}
	bound := true
	in := HubInput{
		Workspace:  layout,
		SharedDirs: layout,
		GlobalDir:  globalDir,
		Projects:   []ProjectRef{{ID: projectID, Slug: slug}},
		SharedDirInUse: func(ctx context.Context, pid, name, src string) ([]AffectedAgent, error) {
			if bound && pid == projectID && name == "scratchpad" {
				return []AffectedAgent{
					{ID: "agent-uuid-1", Name: "dev-1", ContainerID: "abcdef1234567890", Runtime: "docker"},
					{ID: "agent-uuid-2", Name: "ops-2", ContainerID: "fedcba0987654321", Runtime: "docker"},
				}, nil
			}
			return nil, nil
		},
	}

	// Dry run: scratchpad deferred with affected agents; data would-merge; nothing written.
	dryRep, err := Run(context.Background(), in, Options{DryRun: true})
	if err != nil {
		t.Fatalf("dry run error: %v", err)
	}
	if dryRep.Failed() {
		t.Fatalf("dry run unexpectedly failed: %+v", dryRep)
	}
	if dryRep.Deferred() != 1 {
		t.Fatalf("dry run Deferred() = %d, want 1", dryRep.Deferred())
	}
	if got := dryRep.DeferredProjects(); len(got) != 1 || got[0] != projectID {
		t.Fatalf("dry run DeferredProjects() = %v, want [%s]", got, projectID)
	}
	if got := dryRep.PendingProjects(); len(got) != 1 || got[0] != projectID {
		t.Fatalf("dry run PendingProjects() = %v, want [%s]", got, projectID)
	}
	var dryLog bytes.Buffer
	dryRep.WriteLog(&dryLog)
	for _, want := range []string{
		"step 3-shared-dirs deferred",
		"source is bound by 2 running container(s)",
		"  AFFECTED AGENT dev-1 (id=agent-uuid-1, container=abcdef123456, runtime=docker)",
		"  AFFECTED AGENT ops-2 (id=agent-uuid-2, container=fedcba098765, runtime=docker)",
		"step 3-shared-dirs would-merge",
		"deferred=1",
		"dry-run=true",
	} {
		if !strings.Contains(dryLog.String(), want) {
			t.Fatalf("dry-run log missing %q:\n%s", want, dryLog.String())
		}
	}

	// Real run: unbound "data" migrates; bound "scratchpad" stays untouched on disk.
	rep, err := Run(context.Background(), in, Options{})
	if err != nil {
		t.Fatalf("real run error: %v", err)
	}
	if rep.Failed() {
		t.Fatalf("real run unexpectedly failed: %+v", rep)
	}
	if rep.Deferred() != 1 {
		t.Fatalf("real run Deferred() = %d, want 1", rep.Deferred())
	}
	if _, err := os.ReadFile(filepath.Join(sdRoot, "scratchpad", "notes.txt")); err != nil {
		t.Fatalf("bound scratchpad source was moved or deleted: %v", err)
	}
	if matches, _ := filepath.Glob(filepath.Join(sdRoot, "scratchpad.migrated-*")); len(matches) != 0 {
		t.Fatalf("bound scratchpad must not have a .migrated backup, got %v", matches)
	}
	gotData, err := os.ReadFile(filepath.Join(share, "projects", projectID, "shared-dirs", "data", "items.txt"))
	if err != nil || string(gotData) != "unbound content" {
		t.Fatalf("unbound data not migrated: (%q, %v)", gotData, err)
	}

	// Once containers stop, second run migrates scratchpad and reports deferred=0.
	bound = false
	rep2, err := Run(context.Background(), in, Options{})
	if err != nil {
		t.Fatalf("second run error: %v", err)
	}
	if rep2.Deferred() != 0 {
		t.Fatalf("second run Deferred() = %d, want 0", rep2.Deferred())
	}
	var log2 bytes.Buffer
	rep2.WriteLog(&log2)
	if !strings.Contains(log2.String(), "deferred=0") {
		t.Fatalf("second run log missing deferred=0:\n%s", log2.String())
	}
	gotScratch, err := os.ReadFile(filepath.Join(share, "projects", projectID, "shared-dirs", "scratchpad", "notes.txt"))
	if err != nil || string(gotScratch) != "bound content" {
		t.Fatalf("previously deferred scratchpad not migrated: (%q, %v)", gotScratch, err)
	}
}

func TestSharedDirs_InUseErrorFailsClosedAsDeferred(t *testing.T) {
	share := t.TempDir()
	globalDir := t.TempDir()
	projectID := "0f9e8d7c-1111-2222-3333-444455556666"
	slug := "web"

	sdDir := filepath.Join(globalDir, projectkeys.ProjectConfigsDir, projectfs.LocalConfigDirName(slug, projectID), "shared-dirs", "scratchpad")
	if err := os.MkdirAll(sdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sdDir, "a.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	layout := projectfs.Layout{Backend: projectfs.BackendNFS, HostBase: share}
	in := HubInput{
		Workspace:  layout,
		SharedDirs: layout,
		GlobalDir:  globalDir,
		Projects:   []ProjectRef{{ID: projectID, Slug: slug}},
		SharedDirInUse: func(ctx context.Context, pid, name, src string) ([]AffectedAgent, error) {
			return nil, errors.New("docker daemon unavailable")
		},
	}

	rep, err := Run(context.Background(), in, Options{})
	if err != nil {
		t.Fatalf("run error: %v", err)
	}
	if rep.Failed() {
		t.Fatalf("fail-closed defer should not set Failed(): %+v", rep)
	}
	if rep.Deferred() != 1 {
		t.Fatalf("Deferred() = %d, want 1", rep.Deferred())
	}
	if _, err := os.Stat(filepath.Join(sdDir, "a.txt")); err != nil {
		t.Fatalf("source must remain untouched when SharedDirInUse errors: %v", err)
	}
	var log bytes.Buffer
	rep.WriteLog(&log)
	if !strings.Contains(log.String(), "docker daemon unavailable") || !strings.Contains(log.String(), "deferred=1") {
		t.Fatalf("log missing fail-closed reason or deferred=1:\n%s", log.String())
	}
}
