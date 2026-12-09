//go:build unix

/*
Copyright 2026 The Scion Authors.
*/

package hooks

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

func TestCmdRunsAsRoot(t *testing.T) {
	cases := []struct {
		name string
		cmd  *exec.Cmd
		want bool
	}{
		{
			name: "nil cmd is conservative true",
			cmd:  nil,
			want: true,
		},
		{
			name: "nil SysProcAttr inherits root",
			cmd:  exec.Command("/bin/true"),
			want: true,
		},
		{
			name: "nil Credential inherits root",
			cmd: &exec.Cmd{
				Path:        "/bin/true",
				SysProcAttr: &syscall.SysProcAttr{},
			},
			want: true,
		},
		{
			name: "uid 0 runs as root",
			cmd: &exec.Cmd{
				Path: "/bin/true",
				SysProcAttr: &syscall.SysProcAttr{
					Credential: &syscall.Credential{Uid: 0, Gid: 0},
				},
			},
			want: true,
		},
		{
			name: "non-zero uid drops privileges",
			cmd: &exec.Cmd{
				Path: "/bin/true",
				SysProcAttr: &syscall.SysProcAttr{
					Credential: &syscall.Credential{Uid: 1000, Gid: 1000},
				},
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cmdRunsAsRoot(tc.cmd); got != tc.want {
				t.Errorf("cmdRunsAsRoot() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBuildEnforcedCmd_CmdRunsAsRootMatchesPrivilegeDecision(t *testing.T) {
	dir := t.TempDir()
	openScript := func(t *testing.T, name string) (*os.File, string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		f, err := os.Open(p)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return f, p
	}

	m := &LifecycleManager{
		EnforcePrivilegeDrop: true,
		AgentHome:            dir,
		WorkloadUID:          1000,
		WorkloadGID:          1000,
		WorkloadUsername:     "scion",
	}

	t.Run("root-eligible project hook runs as root", func(t *testing.T) {
		f, p := openScript(t, "30-project-custom")
		cmd, err := m.buildEnforcedCmd(f, p, EventPreStart, true)
		if err != nil {
			t.Fatalf("buildEnforcedCmd: %v", err)
		}
		if !cmdRunsAsRoot(cmd) {
			t.Fatal("cmdRunsAsRoot(project hook) = false, want true")
		}
	})

	t.Run("root-eligible harness provision wrapper drops privileges", func(t *testing.T) {
		f, p := openScript(t, HarnessProvisionHookFilename)
		cmd, err := m.buildEnforcedCmd(f, p, EventPreStart, true)
		if err != nil {
			t.Fatalf("buildEnforcedCmd: %v", err)
		}
		if cmdRunsAsRoot(cmd) {
			t.Fatal("cmdRunsAsRoot(20-harness-provision) = true, want false (buildDroppedProvisionCmd drops to WorkloadUID)")
		}
	})

	t.Run("non-root-owned hook drops privileges", func(t *testing.T) {
		f, p := openScript(t, "40-workload")
		cmd, err := m.buildEnforcedCmd(f, p, EventPreStart, false)
		if err != nil {
			t.Fatalf("buildEnforcedCmd: %v", err)
		}
		if cmdRunsAsRoot(cmd) {
			t.Fatal("cmdRunsAsRoot(workload hook) = true, want false")
		}
	})
}

func TestLifecycleManager_EnforcedDroppedScriptDoesNotMarkPreStartRanAsRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires non-root test process so temp dir is non-root-owned")
	}
	dir := t.TempDir()
	preStartDir := filepath.Join(dir, "pre-start.d")
	if err := os.MkdirAll(preStartDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	script := filepath.Join(preStartDir, "10-workload")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	m := &LifecycleManager{
		HooksDirs:            []string{dir},
		Handlers:             make(map[string][]Handler),
		EnforcePrivilegeDrop: true,
		AgentHome:            dir,
		WorkloadUID:          os.Getuid(),
		WorkloadGID:          os.Getgid(),
		WorkloadUsername:     "scion",
	}

	// Running with Credential set may fail with EPERM in an unprivileged test
	// process; either way, the decision was to drop privileges, so
	// PreStartRanAsRoot must remain false.
	_ = m.RunPreStart()
	if m.PreStartRanAsRoot() {
		t.Fatal("PreStartRanAsRoot() = true, want false for a dropped enforced hook")
	}
}

// findRootOwnedTrueBinary returns a real root-owned, non-symlinked system
// `true` binary that prepareEnforcedExec classifies as executable and root-
// eligible, so tests can exercise executeScriptEnforced's asRoot == true path
// without needing root privileges or a production test seam.
func findRootOwnedTrueBinary(t *testing.T) string {
	t.Helper()
	for _, candidate := range []string{"/usr/bin/true", "/bin/true"} {
		prep, err := prepareEnforcedExec(candidate)
		if err != nil {
			continue
		}
		_ = prep.file.Close()
		if prep.executable && prep.asRoot {
			return candidate
		}
	}
	t.Skip("no root-owned, non-symlinked true binary available at /usr/bin/true or /bin/true")
	return ""
}

func TestLifecycleManager_ExecuteScriptEnforced_RootHookSetsPreStartRanAsRoot(t *testing.T) {
	truePath := findRootOwnedTrueBinary(t)

	m := &LifecycleManager{
		EnforcePrivilegeDrop: true,
		AgentHome:            t.TempDir(),
		WorkloadUID:          1000,
		WorkloadGID:          1000,
		WorkloadUsername:     "scion",
	}

	if err := m.executeScriptEnforced(truePath, EventPreStart); err != nil {
		t.Fatalf("executeScriptEnforced(%s, %s): %v", truePath, EventPreStart, err)
	}
	if !m.PreStartRanAsRoot() {
		t.Fatal("PreStartRanAsRoot() = false, want true after enforced root pre-start hook ran")
	}

	// Non-pre-start events must not set PreStartRanAsRoot even when running as root.
	mPost := &LifecycleManager{
		EnforcePrivilegeDrop: true,
		AgentHome:            t.TempDir(),
		WorkloadUID:          1000,
		WorkloadGID:          1000,
		WorkloadUsername:     "scion",
	}
	if err := mPost.executeScriptEnforced(truePath, EventPostStart); err != nil {
		t.Fatalf("executeScriptEnforced(%s, %s): %v", truePath, EventPostStart, err)
	}
	if mPost.PreStartRanAsRoot() {
		t.Fatal("PreStartRanAsRoot() = true, want false after enforced root post-start hook")
	}
}

func TestLifecycleManager_ExecuteScriptEnforced_RootThenDroppedLatchesPreStartRanAsRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires non-root test process so temp dir script is non-root-owned")
	}
	truePath := findRootOwnedTrueBinary(t)

	dir := t.TempDir()
	droppedScript := filepath.Join(dir, "20-workload-dropped")
	if err := os.WriteFile(droppedScript, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	prep, err := prepareEnforcedExec(droppedScript)
	if err != nil {
		t.Fatalf("prepareEnforcedExec(droppedScript): %v", err)
	}
	_ = prep.file.Close()
	if !prep.executable || prep.asRoot {
		t.Fatalf("prepareEnforcedExec(droppedScript) = {executable:%v, asRoot:%v}, want {true, false}", prep.executable, prep.asRoot)
	}

	m := &LifecycleManager{
		EnforcePrivilegeDrop: true,
		AgentHome:            dir,
		WorkloadUID:          os.Getuid(),
		WorkloadGID:          os.Getgid(),
		WorkloadUsername:     "scion",
	}

	// First hook runs as root and latches preStartRanAsRoot = true.
	if err := m.executeScriptEnforced(truePath, EventPreStart); err != nil {
		t.Fatalf("executeScriptEnforced(root): %v", err)
	}
	if !m.PreStartRanAsRoot() {
		t.Fatal("PreStartRanAsRoot() = false after root hook, want true")
	}

	// Subsequent dropped-privilege hook (which may fail with EPERM unprivileged
	// after the flag check) must NOT clear preStartRanAsRoot back to false.
	_ = m.executeScriptEnforced(droppedScript, EventPreStart)
	if !m.PreStartRanAsRoot() {
		t.Fatal("PreStartRanAsRoot() = false after subsequent dropped-privilege hook, want latched true")
	}
}

func TestLifecycleManager_ExecuteScriptEnforced_DroppedOnlySequenceLeavesFlagUnset(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires non-root test process so temp dir scripts are non-root-owned")
	}

	dir := t.TempDir()
	var scripts []string
	for _, name := range []string{"10-dropped-first", "20-dropped-second"} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatalf("WriteFile(%s): %v", name, err)
		}
		prep, err := prepareEnforcedExec(p)
		if err != nil {
			t.Fatalf("prepareEnforcedExec(%s): %v", name, err)
		}
		_ = prep.file.Close()
		if !prep.executable || prep.asRoot {
			t.Fatalf("prepareEnforcedExec(%s) = {executable:%v, asRoot:%v}, want {true, false}", name, prep.executable, prep.asRoot)
		}
		scripts = append(scripts, p)
	}

	m := &LifecycleManager{
		EnforcePrivilegeDrop: true,
		AgentHome:            dir,
		WorkloadUID:          os.Getuid(),
		WorkloadGID:          os.Getgid(),
		WorkloadUsername:     "scion",
	}

	for _, p := range scripts {
		_ = m.executeScriptEnforced(p, EventPreStart)
		if m.PreStartRanAsRoot() {
			t.Fatalf("PreStartRanAsRoot() = true after dropped-privilege hook %s, want false", p)
		}
	}
}
