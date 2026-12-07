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

//go:build unix

package preflight

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// snapshotTree captures every path, mode, size, and modtime under root so tests
// can assert zero filesystem writes occurred.
func snapshotTree(t *testing.T, root string) map[string]string {
	t.Helper()
	snap := make(map[string]string)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		snap[rel] = fmt.Sprintf("%o|%d|%d", info.Mode(), info.Size(), info.ModTime().UnixNano())
		return nil
	})
	if err != nil {
		t.Fatalf("snapshotTree(%s): %v", root, err)
	}
	return snap
}

func TestBrokerLayoutChecks_RealFilesystemReadOnly(t *testing.T) {
	oldMask := syscall.Umask(0o002)
	defer syscall.Umask(oldMask)

	globalDir := filepath.Join(t.TempDir(), ".scion")
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(globalDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Create an unrepairable world-writable dir, a migratable marker, and bare-root debris.
	wwDir := filepath.Join(globalDir, "launch-markers")
	if err := os.MkdirAll(wwDir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(wwDir, 0o777); err != nil {
		t.Fatal(err)
	}

	const projID = "12345678-1234-1234-1234-1234567890ab"
	const slug = "demo-proj"
	projDir := filepath.Join(globalDir, "projects", slug)
	debrisDir := filepath.Join(projDir, "agents", "orphan-agent")
	cfgDir := filepath.Join(globalDir, "project-configs", slug+"__12345678", ".scion")
	for _, d := range []string{projDir, debrisDir, cfgDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{
		filepath.Join(globalDir, "projects"),
		filepath.Join(globalDir, "project-configs"),
		filepath.Join(globalDir, "project-configs", slug+"__12345678"),
	} {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	markerBody := fmt.Sprintf("project-id: %s\nproject-slug: %s\nproject-name: Demo\n", projID, slug)
	if err := os.WriteFile(filepath.Join(projDir, ".scion"), []byte(markerBody), 0o644); err != nil {
		t.Fatal(err)
	}

	before := snapshotTree(t, globalDir)

	reg := NewRegistry()
	reg.Register(BrokerPrivateStatePermissionsCheck())
	reg.Register(BrokerRetiredMarkersCheck())

	rep := reg.RunAll(context.Background(), Env{GlobalDir: globalDir})

	after := snapshotTree(t, globalDir)
	if len(before) != len(after) {
		t.Fatalf("preflight modified filesystem entries: before=%d after=%d", len(before), len(after))
	}
	for k, v := range before {
		if after[k] != v {
			t.Fatalf("preflight mutated %q: before=%s after=%s", k, v, after[k])
		}
	}

	if rep.Blocking != 1 {
		t.Fatalf("blocking = %d, want 1 (findings: %+v)", rep.Blocking, rep.Findings)
	}
	if rep.Warnings != 1 {
		t.Fatalf("warnings = %d, want 1 (findings: %+v)", rep.Warnings, rep.Findings)
	}
	if len(rep.Findings) != 3 {
		t.Fatalf("len(findings) = %d, want 3 (%+v)", len(rep.Findings), rep.Findings)
	}
}

func TestBrokerLayoutChecks_RealMarkerAndRecordContentsNeverLeak(t *testing.T) {
	globalDir := filepath.Join(t.TempDir(), ".scion")
	for _, d := range []string{
		globalDir,
		filepath.Join(globalDir, "projects"),
		filepath.Join(globalDir, "projects", "p-invalid"),
		filepath.Join(globalDir, "projects", "p-mismatch"),
		filepath.Join(globalDir, "projects", "p-conflict"),
		filepath.Join(globalDir, "broker-workspaces"),
		filepath.Join(globalDir, "project-configs", "p-conflict__12345678", ".scion"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{
		filepath.Join(globalDir, "project-configs"),
		filepath.Join(globalDir, "project-configs", "p-conflict__12345678"),
	} {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Invalid project-id containing secret marker value.
	if err := os.WriteFile(filepath.Join(globalDir, "projects", "p-invalid", ".scion"),
		[]byte("project-id: SECRET_MARKER_VALUE\nproject-slug: p-invalid\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 2. Slug mismatch containing secret slug value.
	if err := os.WriteFile(filepath.Join(globalDir, "projects", "p-mismatch", ".scion"),
		[]byte("project-id: 12345678-1234-1234-1234-1234567890ab\nproject-slug: SECRET_SLUG_VALUE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 3. Record conflict containing distinct marker ID and record ID.
	if err := os.WriteFile(filepath.Join(globalDir, "projects", "p-conflict", ".scion"),
		[]byte("project-id: 12345678-1234-1234-1234-1234567890ab\nproject-slug: p-conflict\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalDir, "broker-workspaces", "p-conflict"),
		[]byte("SECRET_RECORD_VALUE"), 0o644); err != nil {
		t.Fatal(err)
	}

	reg := NewRegistry()
	reg.Register(BrokerPrivateStatePermissionsCheck())
	reg.Register(BrokerRetiredMarkersCheck())

	rep := reg.RunAll(context.Background(), Env{GlobalDir: globalDir})
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	out := string(raw)

	for _, forbidden := range []string{
		"SECRET_MARKER_VALUE",
		"SECRET_SLUG_VALUE",
		"SECRET_RECORD_VALUE",
		"12345678-1234-1234-1234-1234567890ab",
		globalDir,
	} {
		if strings.Contains(out, forbidden) {
			t.Errorf("preflight JSON output leaked %q:\n%s", forbidden, out)
		}
	}
	if rep.Blocking != 1 {
		t.Fatalf("blocking = %d, want 1 (report: %s)", rep.Blocking, out)
	}
}
