//go:build unix

// Copyright 2026 The Scion Authors.

package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// deleteRepairingRuntime embeds MockRuntime and implements
// runtime.AgentHomeOwnershipRepairer for delete fallback tests.
type deleteRepairingRuntime struct {
	*runtime.MockRuntime
	localImages map[string]bool
	imageChecks []string
	repairs     []runtime.AgentHomeOwnershipRepair
	onRepair    func(req runtime.AgentHomeOwnershipRepair) error
}

func (r *deleteRepairingRuntime) ImageExists(_ context.Context, image string) (bool, error) {
	r.imageChecks = append(r.imageChecks, image)
	return r.localImages[image], nil
}

func (r *deleteRepairingRuntime) RepairAgentHomeOwnership(_ context.Context, req runtime.AgentHomeOwnershipRepair) error {
	r.repairs = append(r.repairs, req)
	if r.onRepair != nil {
		return r.onRepair(req)
	}
	return nil
}

func setupDeleteRepairProject(t *testing.T, agentName, configJSON string) (projectDir, agentDir, homeDir string) {
	t.Helper()
	tmp := t.TempDir()
	// Resolve symlinks in tmp (e.g. /var -> /private/var on macOS) so paths
	// match guard.check's resolved paths.
	if resolved, err := filepath.EvalSymlinks(tmp); err == nil {
		tmp = resolved
	}
	t.Setenv("HOME", tmp)
	projectDir = filepath.Join(tmp, "proj", ".scion")
	agentDir = filepath.Join(projectDir, "agents", agentName)
	homeDir = filepath.Join(agentDir, "home")
	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	if configJSON != "" {
		if err := os.WriteFile(filepath.Join(agentDir, "scion-agent.json"), []byte(configJSON), 0o644); err != nil {
			t.Fatalf("write scion-agent.json: %v", err)
		}
	}
	return projectDir, agentDir, homeDir
}

func TestRemoveAllInRoot_ForeignOwnedNestedDirReturnsOwnershipError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses DAC permission checks")
	}

	tmp := t.TempDir()
	agentsRoot := filepath.Join(tmp, "agents")
	agentDir := filepath.Join(agentsRoot, "alpha")
	nestedDir := filepath.Join(agentDir, "home", "sub")
	nestedFile := filepath.Join(nestedDir, "secret.txt")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	if err := os.WriteFile(nestedFile, []byte("x"), 0o644); err != nil {
		t.Fatalf("write nested file: %v", err)
	}
	// Make nestedDir 0000 and call removeAllInRoot with makeWritable=false so
	// os.Root.RemoveAll fails with EACCES on the nested directory while
	// reporting only the top-level leaf "alpha".
	if err := os.Chmod(nestedDir, 0o000); err != nil {
		t.Fatalf("chmod 000: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(nestedDir, 0o755) })

	origOwner := agentFilesRootOwner
	origUID := agentFilesProcessUID
	origGID := agentFilesProcessGID
	t.Cleanup(func() {
		agentFilesRootOwner = origOwner
		agentFilesProcessUID = origUID
		agentFilesProcessGID = origGID
	})
	agentFilesProcessUID = func() int { return 1002 }
	agentFilesProcessGID = func() int { return 1002 }
	agentFilesRootOwner = func(path string, _ fs.FileInfo) (int, int, bool) {
		if path == filepath.Join(agentDir, "home") || path == nestedDir {
			return 1000, 1000, true
		}
		return 1002, 1002, true
	}

	err := removeAllInRoot(agentsRoot, "alpha", false)
	if err == nil {
		t.Fatal("expected EACCES error, got nil")
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("expected fs.ErrPermission, got %v", err)
	}
	var ownerErr *AgentFilesOwnershipError
	if !errors.As(err, &ownerErr) {
		t.Fatalf("expected *AgentFilesOwnershipError, got %T: %v", err, err)
	}
	if ownerErr.OwnerUID != 1000 || ownerErr.ProcessUID != 1002 {
		t.Errorf("owner/process UID = %d/%d, want 1000/1002", ownerErr.OwnerUID, ownerErr.ProcessUID)
	}
	wantHome := filepath.Join(agentDir, "home")
	if ownerErr.OwnerPath != wantHome {
		t.Errorf("OwnerPath = %q, want %q", ownerErr.OwnerPath, wantHome)
	}
}

func TestDeleteTarget_PermissionErrorRepairsHomeAndRetries(t *testing.T) {
	projectDir, agentDir, homeDir := setupDeleteRepairProject(t, "alpha", `{"image":"scion-agent:local"}`)
	nestedDir := filepath.Join(homeDir, "locked")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatalf("mkdir locked: %v", err)
	}
	if err := os.WriteFile(filepath.Join(nestedDir, "data.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatalf("write data: %v", err)
	}

	// Simulate EACCES on the first removal attempt until RepairAgentHomeOwnership
	// runs and "fixes" ownership.
	repaired := false
	origRemove := agentFilesRemoveAll
	setSeam(t, &agentFilesRemoveAll, func(rootDir, rel string) error {
		if !repaired {
			return &AgentFilesOwnershipError{
				Path:       filepath.Join(homeDir, "locked", "data.txt"),
				OwnerPath:  homeDir,
				OwnerUID:   1000,
				OwnerGID:   1000,
				ProcessUID: os.Getuid(),
				ProcessGID: os.Getgid(),
				Err:        &fs.PathError{Op: "RemoveAll", Path: "alpha", Err: fs.ErrPermission},
			}
		}
		return origRemove(rootDir, rel)
	})

	rt := &deleteRepairingRuntime{
		MockRuntime: &runtime.MockRuntime{},
		localImages: map[string]bool{"scion-agent:local": true},
		onRepair: func(req runtime.AgentHomeOwnershipRepair) error {
			repaired = true
			return nil
		},
	}
	mgr := NewManager(rt)

	_, err := mgr.DeleteTarget(context.Background(), "alpha", "", runtime.RunRef{}, true, projectDir, false)
	if err != nil {
		t.Fatalf("DeleteTarget failed after repair: %v", err)
	}
	if len(rt.repairs) != 1 {
		t.Fatalf("repairs = %d, want 1", len(rt.repairs))
	}
	if rt.repairs[0].HomeDir != homeDir {
		t.Errorf("repair HomeDir = %q, want %q", rt.repairs[0].HomeDir, homeDir)
	}
	if rt.repairs[0].Image != "scion-agent:local" {
		t.Errorf("repair Image = %q, want %q", rt.repairs[0].Image, "scion-agent:local")
	}
	if rt.repairs[0].UID != os.Getuid() || rt.repairs[0].GID != os.Getgid() {
		t.Errorf("repair UID:GID = %d:%d, want %d:%d", rt.repairs[0].UID, rt.repairs[0].GID, os.Getuid(), os.Getgid())
	}
	if _, statErr := os.Stat(agentDir); !errors.Is(statErr, fs.ErrNotExist) {
		t.Errorf("expected agentDir %s to be removed, stat err = %v", agentDir, statErr)
	}
}

func TestDeleteTarget_Chmod000SubdirRemovedViaFallbackWithoutAgentConfig(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses DAC permission checks")
	}

	// No scion-agent.json (simulating a retry after a prior failed delete
	// already removed scion-agent.json); image comes from project settings.
	projectDir, agentDir, homeDir := setupDeleteRepairProject(t, "alpha", "")
	settingsYAML := "schema_version: \"1\"\ndefault_harness_config: claude\nharness_configs:\n  claude:\n    harness: claude\n    image: scion-claude:local\n"
	if err := os.WriteFile(filepath.Join(projectDir, "settings.yaml"), []byte(settingsYAML), 0o644); err != nil {
		t.Fatalf("write settings.yaml: %v", err)
	}

	lockedDir := filepath.Join(homeDir, "locked")
	if err := os.MkdirAll(lockedDir, 0o755); err != nil {
		t.Fatalf("mkdir locked: %v", err)
	}
	if err := os.WriteFile(filepath.Join(lockedDir, "data.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatalf("write data: %v", err)
	}
	if err := os.Chmod(lockedDir, 0o000); err != nil {
		t.Fatalf("chmod 000: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o755) })

	// Run removeAllInRoot without makeWritable so the kernel genuinely returns
	// EACCES on the chmod 000 subdirectory until RepairAgentHomeOwnership runs.
	setSeam(t, &agentFilesRemoveAll, func(rootDir, rel string) error {
		return removeAllInRoot(rootDir, rel, false)
	})

	rt := &deleteRepairingRuntime{
		MockRuntime: &runtime.MockRuntime{},
		localImages: map[string]bool{"scion-claude:local": true},
		onRepair: func(req runtime.AgentHomeOwnershipRepair) error {
			return os.Chmod(lockedDir, 0o700)
		},
	}
	mgr := NewManager(rt)

	_, err := mgr.DeleteTarget(context.Background(), "alpha", "", runtime.RunRef{}, true, projectDir, false)
	if err != nil {
		t.Fatalf("DeleteTarget failed on chmod 000 tree: %v", err)
	}
	if len(rt.repairs) != 1 {
		t.Fatalf("repairs = %d, want 1", len(rt.repairs))
	}
	if rt.repairs[0].HomeDir != homeDir || rt.repairs[0].Image != "scion-claude:local" {
		t.Errorf("unexpected repair req: %+v", rt.repairs[0])
	}
	if _, statErr := os.Stat(agentDir); !errors.Is(statErr, fs.ErrNotExist) {
		t.Errorf("expected agentDir %s to be removed, stat err = %v", agentDir, statErr)
	}
}

func TestDeleteTarget_PermissionErrorRefusesSymlinkedHome(t *testing.T) {
	projectDir, agentDir, homeDir := setupDeleteRepairProject(t, "alpha", `{"image":"scion-agent:local"}`)
	outsideDir := filepath.Join(t.TempDir(), "outside-target")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}
	sentinel := filepath.Join(outsideDir, "keep.txt")
	if err := os.WriteFile(sentinel, []byte("precious"), 0o644); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}
	// Replace home/ with a symlink pointing outside the agent directory.
	if err := os.RemoveAll(homeDir); err != nil {
		t.Fatalf("remove real home: %v", err)
	}
	if err := os.Symlink(outsideDir, homeDir); err != nil {
		t.Fatalf("symlink home: %v", err)
	}

	setSeam(t, &agentFilesRemoveAll, func(rootDir, rel string) error {
		return &fs.PathError{Op: "RemoveAll", Path: "alpha", Err: fs.ErrPermission}
	})

	rt := &deleteRepairingRuntime{
		MockRuntime: &runtime.MockRuntime{},
		localImages: map[string]bool{"scion-agent:local": true},
	}
	mgr := NewManager(rt)

	_, err := mgr.DeleteTarget(context.Background(), "alpha", "", runtime.RunRef{}, true, projectDir, false)
	if err == nil {
		t.Fatal("expected delete to fail when removal returns EACCES and home is a symlink")
	}
	if len(rt.repairs) != 0 {
		t.Fatalf("RepairAgentHomeOwnership must NEVER be called for a symlinked home; got %+v", rt.repairs)
	}
	if _, statErr := os.Stat(sentinel); statErr != nil {
		t.Fatalf("outside symlink target was touched or removed: %v", statErr)
	}
	if _, statErr := os.Lstat(filepath.Join(agentDir, "home")); statErr != nil {
		t.Fatalf("expected symlinked home to still exist after failed delete: %v", statErr)
	}
}

func TestDeleteTarget_PermissionErrorWhenRepairFailsReturnsOwnershipError(t *testing.T) {
	projectDir, _, homeDir := setupDeleteRepairProject(t, "alpha", `{"image":"scion-agent:local"}`)

	setSeam(t, &agentFilesRemoveAll, func(rootDir, rel string) error {
		return &AgentFilesOwnershipError{
			Path:       filepath.Join(homeDir, ".bashrc"),
			OwnerPath:  homeDir,
			OwnerUID:   1000,
			OwnerGID:   1000,
			ProcessUID: os.Getuid(),
			ProcessGID: os.Getgid(),
			Err:        &fs.PathError{Op: "RemoveAll", Path: "alpha", Err: fs.ErrPermission},
		}
	})

	rt := &deleteRepairingRuntime{
		MockRuntime: &runtime.MockRuntime{},
		localImages: map[string]bool{"scion-agent:local": true},
		onRepair: func(req runtime.AgentHomeOwnershipRepair) error {
			return runtime.ErrAgentHomeRepairUnsupported
		},
	}
	mgr := NewManager(rt)

	_, err := mgr.DeleteTarget(context.Background(), "alpha", "", runtime.RunRef{}, true, projectDir, false)
	if err == nil {
		t.Fatal("expected error when repair fails")
	}
	if !errors.Is(err, ErrAgentFilesDelete) {
		t.Errorf("expected ErrAgentFilesDelete, got %v", err)
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("expected fs.ErrPermission, got %v", err)
	}
	var ownerErr *AgentFilesOwnershipError
	if !errors.As(err, &ownerErr) {
		t.Fatalf("expected *AgentFilesOwnershipError, got %v", err)
	}
	if ownerErr.OwnerPath != homeDir || ownerErr.OwnerUID != 1000 {
		t.Errorf("unexpected ownerErr: %+v", ownerErr)
	}
}

func TestDeleteTarget_NormalDeletionDoesNotCallRepair(t *testing.T) {
	projectDir, agentDir, _ := setupDeleteRepairProject(t, "alpha", `{"image":"scion-agent:local"}`)

	rt := &deleteRepairingRuntime{
		MockRuntime: &runtime.MockRuntime{},
		localImages: map[string]bool{"scion-agent:local": true},
	}
	mgr := NewManager(rt)

	_, err := mgr.DeleteTarget(context.Background(), "alpha", "", runtime.RunRef{}, true, projectDir, false)
	if err != nil {
		t.Fatalf("normal DeleteTarget failed: %v", err)
	}
	if len(rt.repairs) != 0 {
		t.Errorf("normal delete should not call RepairAgentHomeOwnership; got %+v", rt.repairs)
	}
	if len(rt.imageChecks) != 0 {
		t.Errorf("normal delete should not call ImageExists; got %+v", rt.imageChecks)
	}
	if _, statErr := os.Stat(agentDir); !errors.Is(statErr, fs.ErrNotExist) {
		t.Errorf("expected agentDir %s to be removed, stat err = %v", agentDir, statErr)
	}
}

func TestDeleteTarget_NonPermissionAndRefusedErrorsDoNotTriggerRepair(t *testing.T) {
	cases := []struct {
		name      string
		removeErr error
		wantErr   error
	}{
		{
			name:      "non-permission error (fs.ErrInvalid)",
			removeErr: &fs.PathError{Op: "RemoveAll", Path: "alpha", Err: fs.ErrInvalid},
			wantErr:   fs.ErrInvalid,
		},
		{
			name:      "guard refusal wrapping fs.ErrPermission",
			removeErr: fmt.Errorf("%w: %w", ErrAgentFilesDeleteRefused, fs.ErrPermission),
			wantErr:   ErrAgentFilesDeleteRefused,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			projectDir, _, _ := setupDeleteRepairProject(t, "alpha", `{"image":"scion-agent:local"}`)

			setSeam(t, &agentFilesRemoveAll, func(rootDir, rel string) error {
				return tc.removeErr
			})

			rt := &deleteRepairingRuntime{
				MockRuntime: &runtime.MockRuntime{},
				localImages: map[string]bool{"scion-agent:local": true},
			}
			mgr := NewManager(rt)

			_, err := mgr.DeleteTarget(context.Background(), "alpha", "", runtime.RunRef{}, true, projectDir, false)
			if err == nil {
				t.Fatal("expected DeleteTarget to fail")
			}
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("error = %v, want wrapping %v", err, tc.wantErr)
			}
			if len(rt.repairs) != 0 {
				t.Errorf("RepairAgentHomeOwnership must not run for %s; got %+v", tc.name, rt.repairs)
			}
			if len(rt.imageChecks) != 0 {
				t.Errorf("ImageExists must not run for %s; got %+v", tc.name, rt.imageChecks)
			}
		})
	}
}

func TestDeleteTarget_NotEmptyErrorRepairsHomeAndRetries(t *testing.T) {
	projectDir, agentDir, homeDir := setupDeleteRepairProject(t, "alpha", `{"image":"scion-agent:local"}`)

	repaired := false
	origRemove := agentFilesRemoveAll
	setSeam(t, &agentFilesRemoveAll, func(rootDir, rel string) error {
		if !repaired {
			return &fs.PathError{Op: "RemoveAll", Path: "alpha", Err: syscall.ENOTEMPTY}
		}
		return origRemove(rootDir, rel)
	})

	rt := &deleteRepairingRuntime{
		MockRuntime: &runtime.MockRuntime{},
		localImages: map[string]bool{"scion-agent:local": true},
		onRepair: func(req runtime.AgentHomeOwnershipRepair) error {
			repaired = true
			return nil
		},
	}
	mgr := NewManager(rt)

	_, err := mgr.DeleteTarget(context.Background(), "alpha", "", runtime.RunRef{}, true, projectDir, false)
	if err != nil {
		t.Fatalf("DeleteTarget failed on ENOTEMPTY after repair: %v", err)
	}
	if len(rt.repairs) != 1 || rt.repairs[0].HomeDir != homeDir {
		t.Fatalf("repairs = %+v, want 1 repair for %q", rt.repairs, homeDir)
	}
	if _, statErr := os.Stat(agentDir); !errors.Is(statErr, fs.ErrNotExist) {
		t.Errorf("expected agentDir %s to be removed, stat err = %v", agentDir, statErr)
	}
}

// TestResolveDeleteRepairCandidateHomes_EachContainmentLayerIndependently
// pins each containment check in resolveDeleteRepairCandidateHomes so that
// removing any single layer alone causes a test failure (not masked by
// another layer).
func TestResolveDeleteRepairCandidateHomes_EachContainmentLayerIndependently(t *testing.T) {
	t.Run("home Lstat rejects symlink even when target is inside agent dir", func(t *testing.T) {
		// Target is inside agentDir, so guard.check would allow it; only the
		// home Lstat symlink check rejects agentDir/home.
		projectDir, agentDir, homeDir := setupDeleteRepairProject(t, "alpha", "")
		realTarget := filepath.Join(agentDir, "real-home")
		if err := os.MkdirAll(realTarget, 0o755); err != nil {
			t.Fatalf("mkdir real-home: %v", err)
		}
		if err := os.RemoveAll(homeDir); err != nil {
			t.Fatalf("remove home: %v", err)
		}
		if err := os.Symlink(realTarget, homeDir); err != nil {
			t.Fatalf("symlink home: %v", err)
		}

		homes, _ := resolveDeleteRepairCandidateHomes(context.Background(), "alpha", "", projectDir, "")
		if len(homes) != 0 {
			t.Fatalf("expected symlinked home inside agent dir to be rejected by home Lstat, got %v", homes)
		}
	})

	t.Run("guard.check rejects real home dir when agents root is symlinked into project workspace", func(t *testing.T) {
		// Both agentDir and agentDir/home are real directories (not symlinks),
		// so both Lstat checks pass; only guard.check rejects the path because
		// projectDir/agents is a symlink into the project workspace.
		tmp := t.TempDir()
		if resolved, err := filepath.EvalSymlinks(tmp); err == nil {
			tmp = resolved
		}
		t.Setenv("HOME", tmp)

		projectRoot := filepath.Join(tmp, "proj")
		projectDir := filepath.Join(projectRoot, config.DotScion)
		if err := os.MkdirAll(projectDir, 0o755); err != nil {
			t.Fatalf("mkdir projectDir: %v", err)
		}
		wsAgents := filepath.Join(projectRoot, "src")
		realHome := filepath.Join(wsAgents, "alpha", "home")
		if err := os.MkdirAll(realHome, 0o755); err != nil {
			t.Fatalf("mkdir realHome: %v", err)
		}
		if err := os.Symlink(wsAgents, filepath.Join(projectDir, "agents")); err != nil {
			t.Fatalf("symlink agents: %v", err)
		}

		homes, _ := resolveDeleteRepairCandidateHomes(context.Background(), "alpha", "", projectDir, "")
		if len(homes) != 0 {
			t.Fatalf("expected real home under symlinked agents root to be rejected by guard.check, got %v", homes)
		}
	})

	t.Run("agent-dir Lstat rejects symlinked hub state dir even when target is inside agent dir", func(t *testing.T) {
		// In-project agents/alpha is a real dir without home/ (so
		// checkAgentDirContained passes). The hub state dir is a symlink to
		// agents/alpha/sub, which holds a real home/ dir. Both home Lstat and
		// guard.check would allow agents/alpha/sub/home; only the agent-dir
		// Lstat symlink check rejects the symlinked hub state dir.
		projectDir, agentDir, homeDir := setupDeleteRepairProject(t, "alpha", "")
		if err := os.RemoveAll(homeDir); err != nil {
			t.Fatalf("remove home: %v", err)
		}
		nestedTarget := filepath.Join(agentDir, "sub")
		if err := os.MkdirAll(filepath.Join(nestedTarget, "home"), 0o755); err != nil {
			t.Fatalf("mkdir nested home: %v", err)
		}

		hubProjectID := "11111111-2222-3333-4444-555555555555"
		hubAgentDir := hubStateDirToRemove(projectDir, "alpha", hubProjectID, "")
		if hubAgentDir == "" {
			t.Fatal("expected non-empty hubAgentDir for hubProjectID")
		}
		if err := os.MkdirAll(filepath.Dir(hubAgentDir), 0o755); err != nil {
			t.Fatalf("mkdir hub agents parent: %v", err)
		}
		if err := os.Symlink(nestedTarget, hubAgentDir); err != nil {
			t.Fatalf("symlink hubAgentDir: %v", err)
		}

		homes, _ := resolveDeleteRepairCandidateHomes(context.Background(), "alpha", "", projectDir, hubProjectID)
		if len(homes) != 0 {
			t.Fatalf("expected symlinked hubAgentDir to be rejected by agent-dir Lstat, got %v", homes)
		}
	})
}

func TestDeleteRepairAllowed(t *testing.T) {
	const uid, gid = 1001, 1002
	cases := []struct {
		name  string
		owner agentHomeOwner
		want  bool
	}{
		{"local backend, owner is the runtime", agentHomeOwner{backend: "local", uid: uid, gid: gid}, true},
		{"default backend, owner is the runtime", agentHomeOwner{uid: uid, gid: gid}, true},
		{"local backend, other uid", agentHomeOwner{backend: "local", uid: 1000, gid: gid}, false},
		{"nfs, export owned by the runtime", agentHomeOwner{backend: "nfs", uid: uid, gid: gid}, true},
		{"nfs, export uid differs", agentHomeOwner{backend: "nfs", uid: 1000, gid: gid}, false},
		{"nfs, export gid differs", agentHomeOwner{backend: "nfs", uid: uid, gid: 1000}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := deleteRepairAllowed(tc.owner, uid, gid); got != tc.want {
				t.Errorf("deleteRepairAllowed(%+v, %d, %d) = %v, want %v", tc.owner, uid, gid, got, tc.want)
			}
		})
	}
}

// writeNFSWorkspaceSettings makes the global settings (HOME/.scion) declare
// the nfs workspace backend owned by uid:gid.
func writeNFSWorkspaceSettings(t *testing.T, uid, gid int) {
	t.Helper()
	dir := filepath.Join(os.Getenv("HOME"), ".scion")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir settings dir: %v", err)
	}
	settings := fmt.Sprintf(`schema_version: "1"
server:
  project_storage:
    backend: nfs
    nfs:
      uid: %d
      gid: %d
`, uid, gid)
	if err := os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(settings), 0o644); err != nil {
		t.Fatalf("write settings: %v", err)
	}
}

// deleteFailingUntilRepaired makes the first removal fail with a foreign
// owner until the returned flag is set.
func deleteFailingUntilRepaired(t *testing.T, homeDir string) *bool {
	t.Helper()
	repaired := new(bool)
	origRemove := agentFilesRemoveAll
	setSeam(t, &agentFilesRemoveAll, func(rootDir, rel string) error {
		if !*repaired {
			return &AgentFilesOwnershipError{
				Path:       filepath.Join(homeDir, ".copilot", "hooks", "scion.json"),
				OwnerPath:  filepath.Join(homeDir, ".copilot", "hooks"),
				OwnerUID:   0,
				OwnerGID:   0,
				ProcessUID: os.Getuid(),
				ProcessGID: os.Getgid(),
				Err:        &fs.PathError{Op: "RemoveAll", Path: "alpha", Err: fs.ErrPermission},
			}
		}
		return origRemove(rootDir, rel)
	})
	return repaired
}

func TestDeleteTarget_NFSExportOwnedByRuntimeRepairsAndRetries(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("uid 0 maps to the nfs default owner 1000")
	}
	projectDir, agentDir, homeDir := setupDeleteRepairProject(t, "alpha", `{"image":"scion-agent:local"}`)
	writeNFSWorkspaceSettings(t, os.Getuid(), os.Getgid())
	repaired := deleteFailingUntilRepaired(t, homeDir)

	rt := &deleteRepairingRuntime{
		MockRuntime: &runtime.MockRuntime{},
		localImages: map[string]bool{"scion-agent:local": true},
		onRepair: func(runtime.AgentHomeOwnershipRepair) error {
			*repaired = true
			return nil
		},
	}
	_, err := NewManager(rt).DeleteTarget(context.Background(), "alpha", "", runtime.RunRef{}, true, projectDir, false)
	if err != nil {
		t.Fatalf("DeleteTarget failed after repair: %v", err)
	}
	if len(rt.repairs) != 1 {
		t.Fatalf("repairs = %d, want 1", len(rt.repairs))
	}
	if r := rt.repairs[0]; r.HomeDir != homeDir || r.UID != os.Getuid() || r.GID != os.Getgid() {
		t.Errorf("repair = %+v, want home %s owned by %d:%d", r, homeDir, os.Getuid(), os.Getgid())
	}
	if _, statErr := os.Stat(agentDir); !errors.Is(statErr, fs.ErrNotExist) {
		t.Errorf("expected agentDir %s to be removed, stat err = %v", agentDir, statErr)
	}
}

func TestDeleteTarget_NFSExportGroupNotRuntimeSkipsRepair(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("uid 0 maps to the nfs default owner 1000")
	}
	projectDir, agentDir, homeDir := setupDeleteRepairProject(t, "alpha", `{"image":"scion-agent:local"}`)
	writeNFSWorkspaceSettings(t, os.Getuid(), os.Getgid()+1)
	deleteFailingUntilRepaired(t, homeDir)

	rt := &deleteRepairingRuntime{
		MockRuntime: &runtime.MockRuntime{},
		localImages: map[string]bool{"scion-agent:local": true},
	}
	_, err := NewManager(rt).DeleteTarget(context.Background(), "alpha", "", runtime.RunRef{}, true, projectDir, false)
	if err == nil || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("DeleteTarget err = %v, want a permission error", err)
	}
	if len(rt.repairs) != 0 {
		t.Errorf("repairs = %d, want 0: the export's group is not the runtime's", len(rt.repairs))
	}
	if _, statErr := os.Stat(agentDir); statErr != nil {
		t.Errorf("agentDir should remain when the repair is skipped: %v", statErr)
	}
}

// A Hub-started agent has no image in scion-agent.json, and the project's
// harness configs name the image without the hub's image_registry, so neither
// is present locally. The repair must use the image of the agent's runtime
// entry, read before the entry is removed.
func TestDeleteTarget_RepairUsesRuntimeEntryImageWhenConfigHasNone(t *testing.T) {
	projectDir, agentDir, homeDir := setupDeleteRepairProject(t, "alpha", `{"harness":"copilot"}`)
	repaired := deleteFailingUntilRepaired(t, homeDir)

	const fullImage = "registry.example/scion/scion-copilot:latest"
	entryGone := false
	rt := &deleteRepairingRuntime{
		MockRuntime: &runtime.MockRuntime{
			ListFunc: func(_ context.Context, filter map[string]string) ([]api.AgentInfo, error) {
				if entryGone || filter["scion.name"] != "alpha" {
					return nil, nil
				}
				return []api.AgentInfo{
					{ContainerID: "other", Name: "alpha", Image: "registry.example/scion/scion-claude:latest"},
					{ContainerID: "c1", Name: "alpha", Image: fullImage},
				}, nil
			},
			DeleteFunc: func(context.Context, runtime.RunRef) error {
				entryGone = true
				return nil
			},
		},
		localImages: map[string]bool{fullImage: true, "registry.example/scion/scion-claude:latest": true},
		onRepair: func(runtime.AgentHomeOwnershipRepair) error {
			*repaired = true
			return nil
		},
	}
	_, err := NewManager(rt).DeleteTarget(context.Background(), "alpha", "", runtime.RunRef{ID: "c1"}, true, projectDir, false)
	if err != nil {
		t.Fatalf("DeleteTarget failed after repair: %v", err)
	}
	if len(rt.repairs) != 1 {
		t.Fatalf("repairs = %d, want 1", len(rt.repairs))
	}
	if got := rt.repairs[0].Image; got != fullImage {
		t.Errorf("repair Image = %q, want the runtime entry's image %q", got, fullImage)
	}
	if _, statErr := os.Stat(agentDir); !errors.Is(statErr, fs.ErrNotExist) {
		t.Errorf("expected agentDir %s to be removed, stat err = %v", agentDir, statErr)
	}
}

// Without a runtime entry (files only) the image lookup lists nothing and the
// repair falls back to the recorded image as before.
func TestRuntimeImageForDelete_NoEntryID(t *testing.T) {
	called := false
	rt := &runtime.MockRuntime{ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
		called = true
		return nil, nil
	}}
	if got := (&AgentManager{Runtime: rt}).runtimeImageForDelete(context.Background(), "alpha", runtime.RunRef{}); got != "" || called {
		t.Errorf("runtimeImageForDelete = %q (listed %v), want \"\" without listing", got, called)
	}
}
