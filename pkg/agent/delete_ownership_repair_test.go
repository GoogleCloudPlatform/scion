//go:build unix

// Copyright 2026 The Scion Authors.

package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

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
