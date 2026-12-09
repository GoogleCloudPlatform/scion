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
