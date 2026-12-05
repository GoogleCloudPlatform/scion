// Copyright 2026 The Scion Authors.

package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

func newAntigravityRestartEnv(t *testing.T) (*policyTestEnv, string) {
	t.Helper()
	for _, k := range append(append([]string(nil), restartAuthEnvKeys...), "GEMINI_API_KEY", "GOOGLE_API_KEY", "AGY_TOKEN") {
		t.Setenv(k, "")
	}
	src, err := filepath.Abs(filepath.Join("..", "..", "harnesses", "antigravity"))
	if err != nil {
		t.Fatal(err)
	}
	e := newPolicyTestEnv(t)
	dst := filepath.Join(e.scion, "harness-configs", "antigravity")
	if err := os.CopyFS(dst, os.DirFS(src)); err != nil {
		t.Fatalf("copy antigravity harness-config: %v", err)
	}
	return e, dst
}

func runStagedAntigravityProvision(t *testing.T, home string) (string, error) {
	t.Helper()
	cmd := exec.Command("python3",
		filepath.Join(home, ".scion", "harness", "provision.py"),
		"--manifest", filepath.Join(home, ".scion", "harness", "manifest.json"))
	cmd.Env = []string{
		"HOME=" + home,
		"PATH=" + os.Getenv("PATH"),
		"LANG=C.UTF-8",
		"PYTHONDONTWRITEBYTECODE=1",
		"SCION_HARNESS=antigravity",
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TestAntigravityProvision_ConfiguredCommandPathExistsAndCrashRestartRestoresEnv
// verifies two invariants for ptone/scion#7256:
//  1. After provisioning an Antigravity agent, the command path declared in
//     config.yaml (.scion/harness/agy-wrapper.sh) exists and is executable.
//  2. Restarting after a simulated harness crash restores the working harness
//     launch (not a no-auth bare shell) and restores missing shell/tmux rc
//     files (.zshrc, .tmux.conf) in the agent home.
func TestAntigravityProvision_ConfiguredCommandPathExistsAndCrashRestartRestoresEnv(t *testing.T) {
	e, _ := newAntigravityRestartEnv(t)
	var runs []runtime.RunConfig
	rt := &runtime.MockRuntime{
		NameFunc: func() string { return "docker" },
		RunFunc: func(_ context.Context, cfg runtime.RunConfig) (string, error) {
			runs = append(runs, cfg)
			return "cid-agy", nil
		},
	}
	mgr := NewManager(rt)

	first := api.StartOptions{
		Name:          "agy-crash-restart",
		ProjectPath:   e.scion,
		HarnessConfig: "antigravity",
		Env:           map[string]string{"GEMINI_API_KEY": "test-gemini-key-7256"},
	}
	if _, err := mgr.Start(context.Background(), first); err != nil {
		t.Fatalf("first Start: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("expected 1 Run call, got %d", len(runs))
	}
	if runs[0].NoAuth {
		t.Fatal("first start unexpectedly fell back to NoAuth")
	}
	cmd := runs[0].Harness.GetCommand("", false, nil)
	if len(cmd) == 0 || cmd[0] != "/home/scion/.scion/harness/agy-wrapper.sh" {
		t.Fatalf("first start harness command = %v, want /home/scion/.scion/harness/agy-wrapper.sh", cmd)
	}

	home := config.GetAgentHomePath(e.scion, "agy-crash-restart")
	if out, err := runStagedAntigravityProvision(t, home); err != nil {
		t.Fatalf("first provision.py failed: %v\n%s", err, out)
	}
	wrapperPath := filepath.Join(home, ".scion", "harness", "agy-wrapper.sh")
	fi, err := os.Stat(wrapperPath)
	if err != nil {
		t.Fatalf("configured wrapper path does not exist after provisioning: %v", err)
	}
	if fi.Mode()&0o111 == 0 {
		t.Fatalf("configured wrapper path %s is not executable: mode=%v", wrapperPath, fi.Mode())
	}

	// Simulate a harness crash that leaves the container stopped/errored and
	// remove the shell rc, tmux conf, and wrapper to verify restart restores
	// both the harness and the normal shell environment.
	if err := UpdateAgentConfig("agy-crash-restart", e.scion, "error", "docker", ""); err != nil {
		t.Fatalf("mark agent crashed: %v", err)
	}
	for _, rel := range []string{".zshrc", ".tmux.conf", ".scion/harness/agy-wrapper.sh"} {
		if err := os.Remove(filepath.Join(home, rel)); err != nil && !os.IsNotExist(err) {
			t.Fatalf("remove %s: %v", rel, err)
		}
	}

	restart := first
	restart.Env = nil // ambient-only restart must still restore recorded credential
	if _, err := mgr.Start(context.Background(), restart); err != nil {
		t.Fatalf("restart after crash: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("expected 2 Run calls, got %d", len(runs))
	}
	if runs[1].NoAuth {
		t.Fatal("restart after crash unexpectedly landed in NoAuth bare shell")
	}
	restartCmd := runs[1].Harness.GetCommand("", false, nil)
	if len(restartCmd) == 0 || restartCmd[0] != "/home/scion/.scion/harness/agy-wrapper.sh" {
		t.Fatalf("restart harness command = %v, want /home/scion/.scion/harness/agy-wrapper.sh", restartCmd)
	}

	// Verify shell rc and tmux.conf were restored on restart.
	zshrc, err := os.ReadFile(filepath.Join(home, ".zshrc"))
	if err != nil {
		t.Fatalf(".zshrc missing after crash restart: %v", err)
	}
	if !strings.Contains(string(zshrc), "scion-env") {
		t.Errorf(".zshrc does not source scion-env: %q", string(zshrc))
	}
	tmuxConf, err := os.ReadFile(filepath.Join(home, ".tmux.conf"))
	if err != nil {
		t.Fatalf(".tmux.conf missing after crash restart: %v", err)
	}
	if !strings.Contains(string(tmuxConf), "pane-exited") {
		t.Errorf(".tmux.conf missing pane-exited hook: %q", string(tmuxConf))
	}

	// Re-run staged provision.py (as 20-harness-provision does in the restarted
	// container) and confirm the configured wrapper path exists and is executable.
	if out, err := runStagedAntigravityProvision(t, home); err != nil {
		t.Fatalf("restart provision.py failed: %v\n%s", err, out)
	}
	fi, err = os.Stat(wrapperPath)
	if err != nil {
		t.Fatalf("configured wrapper path missing after crash-restart provisioning: %v", err)
	}
	if fi.Mode()&0o111 == 0 {
		t.Fatalf("configured wrapper path %s not executable after restart: mode=%v", wrapperPath, fi.Mode())
	}
}
