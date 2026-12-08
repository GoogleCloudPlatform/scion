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

package agent

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

func TestReadProjectIDStrict_LstatPermissionErrorFailsClosed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}

	parent := filepath.Join(t.TempDir(), "unreadable-project")
	scionDir := filepath.Join(parent, config.DotScion)
	if err := os.MkdirAll(scionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := config.WriteProjectID(scionDir, identityProjA); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })

	id, exists, err := readProjectIDStrict(scionDir)
	if err == nil {
		t.Fatalf("readProjectIDStrict(%q) = (%q, %v, nil), want permission error", scionDir, id, exists)
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("readProjectIDStrict(%q) err = %v, want fs.ErrPermission", scionDir, err)
	}
	if !exists || id != "" {
		t.Fatalf("readProjectIDStrict(%q) = (%q, %v, %v), want (\"\", true, err)", scionDir, id, exists, err)
	}

	// Missing entry still returns (exists=false, err=nil).
	missing := filepath.Join(t.TempDir(), "missing", config.DotScion)
	id, exists, err = readProjectIDStrict(missing)
	if err != nil || exists || id != "" {
		t.Fatalf("readProjectIDStrict(%q) = (%q, %v, %v), want (\"\", false, nil)", missing, id, exists, err)
	}
}

func TestProjectIdentity_UnreadableWorkspaceDoesNotFallBack(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	globalDir := filepath.Join(home, config.DotScion)

	// Set up a hub-managed workspace ~/.scion/projects/alpha with a .scion dir
	// and a broker-workspaces record for identityProjA, plus a matching
	// external config dir for identityProjA.
	const slug = "alpha"
	wsPath := filepath.Join(globalDir, config.ProjectsDir, slug)
	wsScion := filepath.Join(wsPath, config.DotScion)
	if err := os.MkdirAll(wsScion, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := config.WriteProjectID(wsScion, identityProjB); err != nil {
		t.Fatal(err)
	}
	recPath, err := config.BrokerWorkspaceRecordPath(slug)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.WriteWorkspaceRecord(recPath, identityProjA); err != nil {
		t.Fatal(err)
	}

	shortA := (config.ProjectMarker{ProjectID: identityProjA}).ShortUUID()
	extScion := filepath.Join(globalDir, config.ProjectConfigsDir, slug+"__"+shortA, config.DotScion)
	if err := os.MkdirAll(filepath.Join(extScion, "agents"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Make the workspace directory unreadable so os.Lstat(wsPath/.scion) fails
	// with EACCES rather than ENOENT.
	if err := os.Chmod(wsPath, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(wsPath, 0o755) })

	if got := ProjectIDAtPath(wsPath); got != "" {
		t.Fatalf("ProjectIDAtPath(%q) = %q, want \"\" (must not fall back to broker-workspace record on Lstat error)", wsPath, got)
	}
	if PathIdentifiesAs(wsPath, identityProjA) {
		t.Fatalf("PathIdentifiesAs(%q, %q) = true, want false (must not fall back to broker-workspace record on Lstat error)", wsPath, identityProjA)
	}
	if PathIdentifiesAs(extScion, identityProjA) {
		t.Fatalf("PathIdentifiesAs(%q, %q) = true, want false (must fail closed when sibling workspace .scion cannot be stat'd)", extScion, identityProjA)
	}
}
