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

package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

func TestProjectMarker_ShortUUID(t *testing.T) {
	tests := []struct {
		projectID string
		want      string
	}{
		{"550e8400-e29b-41d4-a716-446655440000", "550e8400"},
		{"abcdef12-3456-7890-abcd-ef1234567890", "abcdef12"},
		{"short", "short"},
		{"12345678", "12345678"},
	}
	for _, tt := range tests {
		m := ProjectMarker{ProjectID: tt.projectID, ProjectSlug: "test"}
		if got := m.ShortUUID(); got != tt.want {
			t.Errorf("ShortUUID(%q) = %q, want %q", tt.projectID, got, tt.want)
		}
	}
}

func TestProjectMarker_DirName(t *testing.T) {
	m := ProjectMarker{
		ProjectID:   "550e8400-e29b-41d4-a716-446655440000",
		ProjectName: "My Project",
		ProjectSlug: "my-project",
	}
	want := "my-project__550e8400"
	if got := m.DirName(); got != want {
		t.Errorf("DirName() = %q, want %q", got, want)
	}
}

func TestProjectMarker_ExternalProjectPath(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	m := ProjectMarker{
		ProjectID:   "550e8400-e29b-41d4-a716-446655440000",
		ProjectName: "My Project",
		ProjectSlug: "my-project",
	}

	got, err := m.ExternalProjectPath()
	if err != nil {
		t.Fatalf("ExternalProjectPath() error: %v", err)
	}

	want := filepath.Join(tmpHome, ".scion", "project-configs", "my-project__550e8400", ".scion")
	if got != want {
		t.Errorf("ExternalProjectPath() = %q, want %q", got, want)
	}
}

func TestExtractSlugFromExternalDir(t *testing.T) {
	tests := []struct {
		dirName string
		want    string
	}{
		{"my-project__abc12345", "my-project"},
		{"simple__12345678", "simple"},
		{"no-uuid-separator", ""},
		{"", ""},
		{"slug__", "slug"},
	}
	for _, tt := range tests {
		got := ExtractSlugFromExternalDir(tt.dirName)
		if got != tt.want {
			t.Errorf("ExtractSlugFromExternalDir(%q) = %q, want %q", tt.dirName, got, tt.want)
		}
	}
}

func TestFindProjectRoot_IgnoresRegularFile(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	projectDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(projectDir, ".scion"), []byte("project-id: 550e8400-e29b-41d4-a716-446655440000\nproject-slug: test-project\n"), 0644); err != nil {
		t.Fatal(err)
	}

	origWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(origWd) }()
	_ = os.Chdir(projectDir)

	if got, found := FindProjectRoot(); found {
		t.Errorf("FindProjectRoot() = %q, true; want false for regular .scion file", got)
	}
}

func TestResolveBrokerWorkspaceConfigDir(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	const id = "550e8400-e29b-41d4-a716-446655440000"
	wsPath := filepath.Join(tmpHome, ".scion", "projects", "demo")
	if err := os.MkdirAll(wsPath, 0755); err != nil {
		t.Fatal(err)
	}
	recPath, err := BrokerWorkspaceRecordPath("demo")
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteWorkspaceRecord(recPath, id); err != nil {
		t.Fatal(err)
	}

	got, ok := ResolveBrokerWorkspaceConfigDir(wsPath)
	want := filepath.Join(tmpHome, ".scion", "project-configs", "demo__550e8400", ".scion")
	if !ok || got != want {
		t.Errorf("ResolveBrokerWorkspaceConfigDir(%q) = %q, %v; want %q, true", wsPath, got, ok, want)
	}
	if resolved, isGlobal, err := ResolveProjectPath(wsPath); err != nil || isGlobal || resolved != want {
		t.Errorf("ResolveProjectPath(%q) = %q, %v, %v; want %q, false, nil", wsPath, resolved, isGlobal, err, want)
	}
}

func TestWriteAndReadProjectID(t *testing.T) {
	tmpDir := t.TempDir()
	scionDir := filepath.Join(tmpDir, ".scion")
	_ = os.MkdirAll(scionDir, 0755)

	projectID := "550e8400-e29b-41d4-a716-446655440000"
	if err := WriteProjectID(scionDir, projectID); err != nil {
		t.Fatalf("WriteProjectID failed: %v", err)
	}

	got, err := ReadProjectID(scionDir)
	if err != nil {
		t.Fatalf("ReadProjectID failed: %v", err)
	}
	if got != projectID {
		t.Errorf("ReadProjectID() = %q, want %q", got, projectID)
	}
}

// TestReadProjectID_RejectsSymlinkAndNonRegular pins ReadProjectID to strict
// semantics: symlinks on project-id (external or intra-directory) and on .scion
// itself are refused with scionfs.ErrSymlink, and non-regular project-id
// entries are refused with scionfs.ErrNotRegular.
func TestReadProjectID_RejectsSymlinkAndNonRegular(t *testing.T) {
	const projectID = "550e8400-e29b-41d4-a716-446655440000"

	t.Run("symlinked project-id outside dir rejected", func(t *testing.T) {
		scionDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.MkdirAll(scionDir, 0o755); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "outside-id")
		if err := os.WriteFile(outside, []byte(projectID+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(scionDir, "project-id")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		got, err := ReadProjectID(scionDir)
		if !errors.Is(err, scionfs.ErrSymlink) || got != "" {
			t.Fatalf("ReadProjectID() on external symlink = %q, %v; want \"\", scionfs.ErrSymlink", got, err)
		}
		if _, err := readProjectIDInDir(scionDir); !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("readProjectIDInDir() err = %v; want scionfs.ErrSymlink", err)
		}
	})

	t.Run("symlinked project-id inside dir rejected", func(t *testing.T) {
		scionDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.MkdirAll(scionDir, 0o755); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(scionDir, "real-id")
		if err := os.WriteFile(target, []byte(projectID+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("real-id", filepath.Join(scionDir, "project-id")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		got, err := ReadProjectID(scionDir)
		if !errors.Is(err, scionfs.ErrSymlink) || got != "" {
			t.Fatalf("ReadProjectID() on intra-dir symlink = %q, %v; want \"\", scionfs.ErrSymlink", got, err)
		}
	})

	t.Run("symlinked .scion directory rejected", func(t *testing.T) {
		realDir := filepath.Join(t.TempDir(), "real-scion")
		if err := os.MkdirAll(realDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := WriteProjectID(realDir, projectID); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		got, err := ReadProjectID(linkDir)
		if !errors.Is(err, scionfs.ErrSymlink) || got != "" {
			t.Fatalf("ReadProjectID() on symlinked .scion = %q, %v; want \"\", scionfs.ErrSymlink", got, err)
		}
	})

	t.Run("non-regular project-id rejected", func(t *testing.T) {
		scionDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.MkdirAll(filepath.Join(scionDir, "project-id"), 0o755); err != nil {
			t.Fatal(err)
		}

		got, err := ReadProjectID(scionDir)
		if !errors.Is(err, scionfs.ErrNotRegular) || got != "" {
			t.Fatalf("ReadProjectID() on directory project-id = %q, %v; want \"\", scionfs.ErrNotRegular", got, err)
		}
	})
}

// TestWriteProjectID_RejectsSymlinkAndNonRegular verifies WriteProjectID
// refuses symlinked project-id files, symlinked .scion directories, and
// non-regular project-id entries without writing through or replacing them,
// while still writing regular project-id files.
func TestWriteProjectID_RejectsSymlinkAndNonRegular(t *testing.T) {
	const oldID = "550e8400-e29b-41d4-a716-446655440000"
	const newID = "6ba7b810-9dad-41d1-80b4-00c04fd430c8"

	t.Run("external symlink project-id", func(t *testing.T) {
		scionDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.MkdirAll(scionDir, 0755); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "outside-id")
		if err := os.WriteFile(outside, []byte(oldID+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(scionDir, "project-id")
		if err := os.Symlink(outside, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		if err := writeProjectIDInDir(scionDir, newID); err == nil {
			t.Fatal("writeProjectIDInDir() followed a link leading out of the directory; want an error")
		}
		if got, _ := os.ReadFile(outside); string(got) != oldID+"\n" {
			t.Fatalf("writeProjectIDInDir() changed the link destination to %q", got)
		}

		err := WriteProjectID(scionDir, newID)
		if !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("WriteProjectID() error = %v; want scionfs.ErrSymlink", err)
		}
		if got, _ := os.ReadFile(outside); string(got) != oldID+"\n" {
			t.Fatalf("WriteProjectID() changed the link destination to %q, want %q", got, oldID+"\n")
		}
		if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("project-id is no longer a symbolic link: %v, %v", info, err)
		}
	})

	t.Run("intra-dir symlink project-id", func(t *testing.T) {
		scionDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.MkdirAll(scionDir, 0755); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(scionDir, "real-id")
		if err := os.WriteFile(target, []byte(oldID+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(scionDir, "project-id")
		if err := os.Symlink("real-id", link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		err := WriteProjectID(scionDir, newID)
		if !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("WriteProjectID() error = %v; want scionfs.ErrSymlink", err)
		}
		if got, _ := os.ReadFile(target); string(got) != oldID+"\n" {
			t.Fatalf("WriteProjectID() changed intra-dir link destination to %q, want %q", got, oldID+"\n")
		}
	})

	t.Run("symlinked .scion directory", func(t *testing.T) {
		realDir := filepath.Join(t.TempDir(), "real-scion")
		if err := os.MkdirAll(realDir, 0755); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		err := WriteProjectID(linkDir, newID)
		if !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("WriteProjectID() on symlinked dir error = %v; want scionfs.ErrSymlink", err)
		}
		if _, statErr := os.Lstat(filepath.Join(realDir, "project-id")); !os.IsNotExist(statErr) {
			t.Fatalf("WriteProjectID() created project-id inside symlink target dir (lstat err = %v)", statErr)
		}
	})

	t.Run("non-regular project-id directory", func(t *testing.T) {
		scionDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.MkdirAll(filepath.Join(scionDir, "project-id"), 0755); err != nil {
			t.Fatal(err)
		}

		err := WriteProjectID(scionDir, newID)
		if !errors.Is(err, scionfs.ErrNotRegular) {
			t.Fatalf("WriteProjectID() on directory project-id error = %v; want scionfs.ErrNotRegular", err)
		}
	})

	t.Run("regular file absent and overwrite", func(t *testing.T) {
		scionDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.MkdirAll(scionDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := WriteProjectID(scionDir, oldID); err != nil {
			t.Fatalf("WriteProjectID() initial write error = %v", err)
		}
		if got, err := ReadProjectID(scionDir); err != nil || got != oldID {
			t.Fatalf("ReadProjectID() = %q, %v; want %q", got, err, oldID)
		}
		if err := WriteProjectID(scionDir, newID); err != nil {
			t.Fatalf("WriteProjectID() overwrite error = %v", err)
		}
		if got, err := ReadProjectID(scionDir); err != nil || got != newID {
			t.Fatalf("ReadProjectID() = %q, %v; want %q", got, err, newID)
		}
	})
}

func TestScionfsSentinel_ErrModeTooOpenBeforeErrOwnership(t *testing.T) {
	wrapped := fmt.Errorf("open /tmp/host/path: %w", scionfs.ErrModeTooOpen)
	if got := scionfsSentinel(wrapped); got != scionfs.ErrModeTooOpen {
		t.Fatalf("scionfsSentinel(ErrModeTooOpen) = %v; want %v", got, scionfs.ErrModeTooOpen)
	}
	if got := scionfsSentinel(fmt.Errorf("open /tmp/host/path: %w", scionfs.ErrOwnership)); got != scionfs.ErrOwnership {
		t.Fatalf("scionfsSentinel(ErrOwnership) = %v; want %v", got, scionfs.ErrOwnership)
	}
}

func TestReadProjectID_NotExist(t *testing.T) {
	tmpDir := t.TempDir()
	_, err := ReadProjectID(tmpDir)
	if err == nil {
		t.Fatal("expected error for missing project-id")
	}
	if !os.IsNotExist(err) {
		t.Errorf("expected os.IsNotExist error, got: %v", err)
	}
}

func TestGetGitProjectExternalConfigDir(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	projectDir := filepath.Join(t.TempDir(), "my-repo", ".scion")
	_ = os.MkdirAll(projectDir, 0755)
	_ = WriteProjectID(projectDir, "550e8400-e29b-41d4-a716-446655440000")

	got, err := GetGitProjectExternalConfigDir(projectDir)
	if err != nil {
		t.Fatalf("GetGitProjectExternalConfigDir failed: %v", err)
	}

	want := filepath.Join(tmpHome, ".scion", "project-configs", "my-repo__550e8400", ".scion")
	if got != want {
		t.Errorf("GetGitProjectExternalConfigDir() = %q, want %q", got, want)
	}
}

func TestGetGitProjectExternalConfigDir_NoProjectID(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	projectDir := filepath.Join(t.TempDir(), "my-repo", ".scion")
	_ = os.MkdirAll(projectDir, 0755)

	got, err := GetGitProjectExternalConfigDir(projectDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "" {
		t.Errorf("expected empty string for missing project-id, got %q", got)
	}
}

func TestGetGitProjectExternalAgentsDir(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	// Create a simulated git project .scion dir with project-id
	projectDir := filepath.Join(t.TempDir(), "my-repo", ".scion")
	_ = os.MkdirAll(projectDir, 0755)
	_ = WriteProjectID(projectDir, "550e8400-e29b-41d4-a716-446655440000")

	got, err := GetGitProjectExternalAgentsDir(projectDir)
	if err != nil {
		t.Fatalf("GetGitProjectExternalAgentsDir failed: %v", err)
	}

	want := filepath.Join(tmpHome, ".scion", "project-configs", "my-repo__550e8400", ".scion", "agents")
	if got != want {
		t.Errorf("GetGitProjectExternalAgentsDir() = %q, want %q", got, want)
	}
}

func TestGetGitProjectExternalAgentsDir_NoProjectID(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	// Create a .scion dir without project-id
	projectDir := filepath.Join(t.TempDir(), "my-repo", ".scion")
	_ = os.MkdirAll(projectDir, 0755)

	got, err := GetGitProjectExternalAgentsDir(projectDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "" {
		t.Errorf("expected empty string for missing project-id, got %q", got)
	}
}

func TestGetAgentHomePath_GitProjectSplitStorage(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	// Create a git project with project-id (split storage)
	projectDir := filepath.Join(t.TempDir(), "my-repo", ".scion")
	_ = os.MkdirAll(projectDir, 0755)
	_ = WriteProjectID(projectDir, "550e8400-e29b-41d4-a716-446655440000")

	got := GetAgentHomePath(projectDir, "test-agent")
	want := filepath.Join(tmpHome, ".scion", "project-configs", "my-repo__550e8400", ".scion", "agents", "test-agent", "home")
	if got != want {
		t.Errorf("GetAgentHomePath() = %q, want %q", got, want)
	}
}

func TestGetAgentHomePath_NoProjectID(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	// Create a .scion dir without project-id (fallback to in-repo)
	projectDir := filepath.Join(t.TempDir(), "my-repo", ".scion")
	_ = os.MkdirAll(projectDir, 0755)

	got := GetAgentHomePath(projectDir, "test-agent")
	want := filepath.Join(projectDir, "agents", "test-agent", "home")
	if got != want {
		t.Errorf("GetAgentHomePath() = %q, want %q", got, want)
	}
}

func TestGetAgentDir_SharedWorkspaceUsesExternal(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	// Git project with project-id (split storage)
	projectDir := filepath.Join(t.TempDir(), "my-repo", ".scion")
	_ = os.MkdirAll(projectDir, 0755)
	_ = WriteProjectID(projectDir, "550e8400-e29b-41d4-a716-446655440000")

	got := GetAgentDir(projectDir, "test-agent", true)
	want := filepath.Join(tmpHome, ".scion", "project-configs", "my-repo__550e8400", ".scion", "agents", "test-agent")
	if got != want {
		t.Errorf("GetAgentDir(sharedWorkspace=true) = %q, want %q", got, want)
	}
}

func TestGetAgentDir_WorktreeModeStaysInProject(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	// Git project with project-id (split storage), but caller is NOT shared-workspace
	projectDir := filepath.Join(t.TempDir(), "my-repo", ".scion")
	_ = os.MkdirAll(projectDir, 0755)
	_ = WriteProjectID(projectDir, "550e8400-e29b-41d4-a716-446655440000")

	got := GetAgentDir(projectDir, "test-agent", false)
	want := filepath.Join(projectDir, "agents", "test-agent")
	if got != want {
		t.Errorf("GetAgentDir(sharedWorkspace=false) = %q, want %q", got, want)
	}
}

func TestGetAgentDir_SharedWorkspaceWithoutProjectIDFallsBack(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	// .scion dir without project-id — split storage not initialized
	projectDir := filepath.Join(t.TempDir(), "my-repo", ".scion")
	_ = os.MkdirAll(projectDir, 0755)

	got := GetAgentDir(projectDir, "test-agent", true)
	want := filepath.Join(projectDir, "agents", "test-agent")
	if got != want {
		t.Errorf("GetAgentDir(sharedWorkspace=true, no project-id) = %q, want %q", got, want)
	}
}

func TestResolveAgentDir_PrefersExternalWhenScionAgentJSONExists(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	projectDir := filepath.Join(t.TempDir(), "my-repo", ".scion")
	_ = os.MkdirAll(projectDir, 0755)
	_ = WriteProjectID(projectDir, "550e8400-e29b-41d4-a716-446655440000")

	// Populate the external dir with a scion-agent.json (shared-workspace layout)
	extAgentDir := filepath.Join(tmpHome, ".scion", "project-configs", "my-repo__550e8400", ".scion", "agents", "test-agent")
	if err := os.MkdirAll(extAgentDir, 0755); err != nil {
		t.Fatalf("mkdir external agent dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(extAgentDir, "scion-agent.json"), []byte("{}"), 0644); err != nil {
		t.Fatalf("write scion-agent.json: %v", err)
	}

	got := ResolveAgentDir(projectDir, "test-agent")
	if got != extAgentDir {
		t.Errorf("ResolveAgentDir() = %q, want %q", got, extAgentDir)
	}
}

func TestResolveAgentDir_FallsBackToInProjectWhenExternalAbsent(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	projectDir := filepath.Join(t.TempDir(), "my-repo", ".scion")
	_ = os.MkdirAll(projectDir, 0755)
	_ = WriteProjectID(projectDir, "550e8400-e29b-41d4-a716-446655440000")

	// Worktree-mode layout: scion-agent.json lives in-project, only home/ is external.
	// (We do not create the external scion-agent.json.)
	got := ResolveAgentDir(projectDir, "test-agent")
	want := filepath.Join(projectDir, "agents", "test-agent")
	if got != want {
		t.Errorf("ResolveAgentDir() = %q, want %q", got, want)
	}
}

func TestIsHubContext(t *testing.T) {
	// Clear all hub env vars
	t.Setenv("SCION_HUB_ENDPOINT", "")
	t.Setenv("SCION_HUB_URL", "")
	t.Setenv("SCION_PROJECT_ID", "")

	if IsHubContext() {
		t.Error("expected IsHubContext() = false when no hub env vars are set")
	}

	// SCION_HUB_ENDPOINT alone
	t.Setenv("SCION_HUB_ENDPOINT", "http://hub.example.com")
	if !IsHubContext() {
		t.Error("expected IsHubContext() = true when SCION_HUB_ENDPOINT is set")
	}
	t.Setenv("SCION_HUB_ENDPOINT", "")

	// SCION_HUB_URL alone (legacy)
	t.Setenv("SCION_HUB_URL", "http://hub.example.com")
	if !IsHubContext() {
		t.Error("expected IsHubContext() = true when SCION_HUB_URL is set")
	}
	t.Setenv("SCION_HUB_URL", "")

	// SCION_PROJECT_ID alone (broker-dispatched)
	t.Setenv("SCION_PROJECT_ID", "project-uuid-123")
	if !IsHubContext() {
		t.Error("expected IsHubContext() = true when SCION_PROJECT_ID is set")
	}
	t.Setenv("SCION_PROJECT_ID", "")

	// SCION_GROVE_ID is no longer read.
	t.Setenv("SCION_GROVE_ID", "grove-uuid-123")
	if IsHubContext() {
		t.Error("expected IsHubContext() = false when only SCION_GROVE_ID is set")
	}
}

func TestGetProjectName_ExternalDir(t *testing.T) {
	// Test that GetProjectName extracts the slug from external directory names
	tests := []struct {
		dir  string
		want string
	}{
		{"/home/user/.scion/project-configs/my-project__abc12345/.scion", "my-project"},
		{"/home/user/.scion/project-configs/cool-app__12345678/.scion", "cool-app"},
		{"/home/user/projects/simple/.scion", "simple"},
	}
	for _, tt := range tests {
		got := GetProjectName(tt.dir)
		if got != tt.want {
			t.Errorf("GetProjectName(%q) = %q, want %q", tt.dir, got, tt.want)
		}
	}
}

func TestProjectMarker_HasCanonicalDirName(t *testing.T) {
	for _, tc := range []struct {
		slug, id string
		want     bool
	}{
		{"my-project", "0a1b2c3d-1111-2222-3333-444455556666", true},
		{"a", "x", true},
		{"", "0a1b2c3d-1111-2222-3333-444455556666", false},
		{"My-Project", "0a1b2c3d-1111-2222-3333-444455556666", false},
		{"my-project-", "0a1b2c3d-1111-2222-3333-444455556666", false},
		{"my/project", "0a1b2c3d-1111-2222-3333-444455556666", false},
		{"my-project", "", false},
		{"my-project", "bad id!", false},
	} {
		m := ProjectMarker{ProjectID: tc.id, ProjectSlug: tc.slug}
		if got := m.HasCanonicalDirName(); got != tc.want {
			t.Errorf("HasCanonicalDirName(slug %q, id %q) = %v, want %v", tc.slug, tc.id, got, tc.want)
		}
	}
}

func TestReadProjectIDStrict(t *testing.T) {
	const validID = "550e8400-e29b-41d4-a716-446655440000"

	t.Run("valid regular file", func(t *testing.T) {
		scionDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.MkdirAll(scionDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := WriteProjectID(scionDir, validID); err != nil {
			t.Fatal(err)
		}
		got, err := ReadProjectIDStrict(scionDir)
		if err != nil || got != validID {
			t.Fatalf("ReadProjectIDStrict() = %q, %v; want %q, nil", got, err, validID)
		}
	})

	t.Run("valid file at exact size bound succeeds", func(t *testing.T) {
		scionDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.MkdirAll(scionDir, 0o755); err != nil {
			t.Fatal(err)
		}
		padded := validID + strings.Repeat(" ", int(MaxProjectIDFileBytes)-len(validID))
		if err := os.WriteFile(filepath.Join(scionDir, "project-id"), []byte(padded), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := ReadProjectIDStrict(scionDir)
		if err != nil || got != validID {
			t.Fatalf("ReadProjectIDStrict() at exact bound = %q, %v; want %q, nil", got, err, validID)
		}
	})

	t.Run("oversize file fails closed with ErrProjectIDFileTooLarge", func(t *testing.T) {
		scionDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.MkdirAll(scionDir, 0o755); err != nil {
			t.Fatal(err)
		}
		// Valid ID prefix padded past MaxProjectIDFileBytes so a partial read
		// would otherwise trim to validID.
		oversize := validID + strings.Repeat(" ", int(MaxProjectIDFileBytes)-len(validID)+1)
		if err := os.WriteFile(filepath.Join(scionDir, "project-id"), []byte(oversize), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := ReadProjectIDStrict(scionDir)
		if !errors.Is(err, ErrProjectIDFileTooLarge) || got != "" {
			t.Fatalf("ReadProjectIDStrict() on oversize file = %q, %v; want \"\", ErrProjectIDFileTooLarge", got, err)
		}
	})

	t.Run("symlinked project-id outside dir rejected", func(t *testing.T) {
		scionDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.MkdirAll(scionDir, 0o755); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "outside-id")
		if err := os.WriteFile(outside, []byte(validID+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(scionDir, "project-id")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		got, err := ReadProjectIDStrict(scionDir)
		if !errors.Is(err, scionfs.ErrSymlink) || got != "" {
			t.Fatalf("ReadProjectIDStrict() on external symlink = %q, %v; want \"\", scionfs.ErrSymlink", got, err)
		}
	})

	t.Run("symlinked project-id inside dir rejected", func(t *testing.T) {
		scionDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.MkdirAll(scionDir, 0o755); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(scionDir, "real-id")
		if err := os.WriteFile(target, []byte(validID+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("real-id", filepath.Join(scionDir, "project-id")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		got, err := ReadProjectIDStrict(scionDir)
		if !errors.Is(err, scionfs.ErrSymlink) || got != "" {
			t.Fatalf("ReadProjectIDStrict() on intra-dir symlink = %q, %v; want \"\", scionfs.ErrSymlink", got, err)
		}
	})

	t.Run("symlinked .scion directory rejected", func(t *testing.T) {
		realDir := filepath.Join(t.TempDir(), "real-scion")
		if err := os.MkdirAll(realDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := WriteProjectID(realDir, validID); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		got, err := ReadProjectIDStrict(linkDir)
		if !errors.Is(err, scionfs.ErrSymlink) || got != "" {
			t.Fatalf("ReadProjectIDStrict() on symlinked .scion = %q, %v; want \"\", scionfs.ErrSymlink", got, err)
		}
	})

	t.Run("non-regular project-id rejected", func(t *testing.T) {
		scionDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.MkdirAll(filepath.Join(scionDir, "project-id"), 0o755); err != nil {
			t.Fatal(err)
		}
		got, err := ReadProjectIDStrict(scionDir)
		if !errors.Is(err, scionfs.ErrNotRegular) || got != "" {
			t.Fatalf("ReadProjectIDStrict() on directory project-id = %q, %v; want \"\", scionfs.ErrNotRegular", got, err)
		}
	})

	t.Run("non-directory .scion rejected with ErrNotDirectory", func(t *testing.T) {
		markerFile := filepath.Join(t.TempDir(), ".scion")
		if err := os.WriteFile(markerFile, []byte("project-id: "+validID+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := ReadProjectIDStrict(markerFile)
		if !errors.Is(err, scionfs.ErrNotDirectory) || got != "" {
			t.Fatalf("ReadProjectIDStrict() on marker file = %q, %v; want \"\", scionfs.ErrNotDirectory", got, err)
		}
	})

	t.Run("missing dir or file reports ErrNotExist", func(t *testing.T) {
		if _, err := ReadProjectIDStrict(""); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("ReadProjectIDStrict(\"\") err = %v; want fs.ErrNotExist", err)
		}
		if _, err := ReadProjectIDStrict(filepath.Join(t.TempDir(), "missing")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("ReadProjectIDStrict(missing) err = %v; want fs.ErrNotExist", err)
		}
		emptyDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.MkdirAll(emptyDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadProjectIDStrict(emptyDir); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("ReadProjectIDStrict(emptyDir) err = %v; want fs.ErrNotExist", err)
		}
	})

	t.Run("invalid project ID rejected", func(t *testing.T) {
		scionDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.MkdirAll(scionDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(scionDir, "project-id"), []byte("../escape\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := ReadProjectIDStrict(scionDir)
		if !errors.Is(err, ErrInvalidProjectID) || got != "" {
			t.Fatalf("ReadProjectIDStrict() on invalid ID = %q, %v; want \"\", ErrInvalidProjectID", got, err)
		}
	})
}

func TestReadProjectID_OversizeFailsClosed(t *testing.T) {
	const validID = "550e8400-e29b-41d4-a716-446655440000"
	scionDir := filepath.Join(t.TempDir(), ".scion")
	if err := os.MkdirAll(scionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oversize := validID + strings.Repeat(" ", int(MaxProjectIDFileBytes)-len(validID)+1)
	if err := os.WriteFile(filepath.Join(scionDir, "project-id"), []byte(oversize), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := ReadProjectID(scionDir)
	if !errors.Is(err, ErrProjectIDFileTooLarge) || got != "" {
		t.Fatalf("ReadProjectID() on oversize file = %q, %v; want \"\", ErrProjectIDFileTooLarge", got, err)
	}
}

func TestWriteProjectIDStrict(t *testing.T) {
	const id1 = "550e8400-e29b-41d4-a716-446655440000"
	const id2 = "6ba7b810-9dad-41d1-80b4-00c04fd430c8"

	t.Run("writes regular file and overwrites atomically", func(t *testing.T) {
		scionDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.MkdirAll(scionDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := WriteProjectIDStrict(scionDir, id1); err != nil {
			t.Fatalf("WriteProjectIDStrict(id1): %v", err)
		}
		info, err := os.Lstat(filepath.Join(scionDir, "project-id"))
		if err != nil {
			t.Fatalf("Lstat: %v", err)
		}
		if !info.Mode().IsRegular() {
			t.Fatalf("project-id mode = %v; want regular file", info.Mode())
		}
		got, err := ReadProjectIDStrict(scionDir)
		if err != nil || got != id1 {
			t.Fatalf("ReadProjectIDStrict() = %q, %v; want %q, nil", got, err, id1)
		}

		if err := WriteProjectIDStrict(scionDir, id2); err != nil {
			t.Fatalf("WriteProjectIDStrict(id2): %v", err)
		}
		got, err = ReadProjectIDStrict(scionDir)
		if err != nil || got != id2 {
			t.Fatalf("ReadProjectIDStrict() after overwrite = %q, %v; want %q, nil", got, err, id2)
		}
	})

	t.Run("rejects invalid project ID without writing", func(t *testing.T) {
		scionDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.MkdirAll(scionDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := WriteProjectIDStrict(scionDir, "../escape"); !errors.Is(err, ErrInvalidProjectID) {
			t.Fatalf("WriteProjectIDStrict(invalid) = %v; want ErrInvalidProjectID", err)
		}
		if _, err := os.Lstat(filepath.Join(scionDir, "project-id")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("expected no project-id file after invalid write, Lstat err = %v", err)
		}
	})

	t.Run("refuses symlinked project-id without modifying target", func(t *testing.T) {
		scionDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.MkdirAll(scionDir, 0o755); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "outside-id")
		if err := os.WriteFile(outside, []byte(id1+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(scionDir, "project-id")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if err := WriteProjectIDStrict(scionDir, id2); !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("WriteProjectIDStrict(symlink) = %v; want scionfs.ErrSymlink", err)
		}
		got, err := os.ReadFile(outside)
		if err != nil || string(got) != id1+"\n" {
			t.Fatalf("outside target modified: %q, %v; want %q", got, err, id1+"\n")
		}
	})

	t.Run("refuses symlinked .scion directory", func(t *testing.T) {
		realDir := filepath.Join(t.TempDir(), "real-scion")
		if err := os.MkdirAll(realDir, 0o755); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if err := WriteProjectIDStrict(linkDir, id1); !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("WriteProjectIDStrict(symlinked dir) = %v; want scionfs.ErrSymlink", err)
		}
	})

	t.Run("refuses non-regular project-id", func(t *testing.T) {
		scionDir := filepath.Join(t.TempDir(), ".scion")
		if err := os.MkdirAll(filepath.Join(scionDir, "project-id"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := WriteProjectIDStrict(scionDir, id1); !errors.Is(err, scionfs.ErrNotRegular) {
			t.Fatalf("WriteProjectIDStrict(dir target) = %v; want scionfs.ErrNotRegular", err)
		}
	})
}
