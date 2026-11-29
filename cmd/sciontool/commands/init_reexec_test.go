/*
Copyright 2025 The Scion Authors.
*/

package commands

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/rootexec"
	"github.com/GoogleCloudPlatform/scion/pkg/stagedsecrets"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
)

// TestProcEnvironRetainsUnsetVar demonstrates the underlying kernel behavior
// that this fix addresses: os.Unsetenv removes a variable from Go's in-process
// environment, but /proc/self/environ — which is populated by the kernel from
// the original execve(2) arguments — still contains the variable.
func TestProcEnvironRetainsUnsetVar(t *testing.T) {
	if _, err := os.Stat("/proc/self/environ"); err != nil {
		t.Skip("skipping: /proc/self/environ not available")
	}

	const testKey = "SCION_TEST_PROC_ENVIRON_RETENTION"
	const testVal = "secret-value-12345"

	// Check whether the test process itself was launched with this env var.
	// If not, the test can still verify the Go-level behavior but cannot
	// make assertions about /proc/self/environ (which only reflects vars
	// present at execve time).
	procEnvData, err := os.ReadFile("/proc/self/environ")
	if err != nil {
		t.Fatalf("failed to read /proc/self/environ: %v", err)
	}

	// Even without being in the initial execve env, we can verify that
	// os.Unsetenv clears the Go-level view:
	t.Setenv(testKey, testVal)
	if got := os.Getenv(testKey); got != testVal {
		t.Fatalf("Setenv/Getenv mismatch: got %q, want %q", got, testVal)
	}
	_ = os.Unsetenv(testKey)
	if got := os.Getenv(testKey); got != "" {
		t.Fatalf("os.Getenv should return empty after Unsetenv, got %q", got)
	}

	// The /proc/self/environ file is NUL-delimited. If our test key was
	// present in the initial environment (e.g., a parent test runner set
	// it), verify it persists in /proc even after Unsetenv.
	entries := bytes.Split(procEnvData, []byte{0})
	prefix := testKey + "="
	for _, entry := range entries {
		if strings.HasPrefix(string(entry), prefix) {
			// The var was in the initial execve env. After os.Unsetenv it
			// should still appear in /proc/self/environ — this is the
			// kernel behavior that re-exec fixes.
			t.Logf("Confirmed: %s persists in /proc/self/environ after os.Unsetenv (expected kernel behavior)", testKey)
			return
		}
	}
	// The var was not in the initial execve env, so we can't verify the
	// /proc retention. That's fine — the Go-level Unsetenv behavior above
	// is still validated.
	t.Logf("%s was not in initial execve environment; /proc retention not testable in this run", testKey)
}

// TestStagedSecretsEnvVarName verifies the constant used in the re-exec
// guard matches the expected environment variable name.
func TestStagedSecretsEnvVarName(t *testing.T) {
	if stagedsecrets.EnvVar != "SCION_STAGED_SECRETS" {
		t.Errorf("stagedsecrets.EnvVar = %q, want %q", stagedsecrets.EnvVar, "SCION_STAGED_SECRETS")
	}
}

// TestReExecWithCleanEnv_UsesProcSelfExe verifies reExecWithCleanEnv re-execs
// via rootexec.SelfExe() ("/proc/self/exe"), never a path resolved from disk
// (os.Executable()): the latter re-reads this binary's on-disk path, which a
// workload could have replaced since this process started, and would then
// have that planted binary re-executed as root. We cannot test the actual
// execve in-process (it replaces the process image), so this checks the
// prerequisite that "/proc/self/exe" is present and executable in this
// environment, and that rootexec.SelfExe() is exactly that magic path (not,
// e.g., something EvalSymlinks resolved it to).
func TestReExecWithCleanEnv_UsesProcSelfExe(t *testing.T) {
	if got := rootexec.SelfExe(); got != "/proc/self/exe" {
		t.Fatalf("rootexec.SelfExe() = %q, want /proc/self/exe", got)
	}
	if _, err := os.Stat(rootexec.SelfExe()); err != nil {
		t.Fatalf("/proc/self/exe not accessible in this environment: %v — reExecWithCleanEnv would also fail", err)
	}
}

// TestReExecIntegration is a subprocess-based test that verifies the full
// re-exec flow: sciontool init with SCION_STAGED_SECRETS set should produce
// a process whose /proc environ does not contain the secret.
//
// This test requires building sciontool and is skipped in short mode.
func TestReExecIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if os.Getenv("SCION_INTEGRATION_TEST") == "" {
		t.Skip("skipping integration test: SCION_INTEGRATION_TEST not set")
	}
	if os.Geteuid() == 0 {
		t.Skip("skipping integration test as root: subprocess runs real sciontool init against container paths")
	}
	if _, err := os.Stat("/proc/self/environ"); err != nil {
		t.Skip("skipping: /proc filesystem not available")
	}

	testutil.ScrubHubEnv(t)

	// Build sciontool
	binPath := buildSciontool(t)

	// Create a temporary home directory for secrets staging
	tmpHome := t.TempDir()

	// Create a minimal SCION_STAGED_SECRETS payload (empty secrets)
	// The base64 of {"file_secrets":[],"variable_secrets":{}} is:
	// eyJmaWxlX3NlY3JldHMiOltdLCJ2YXJpYWJsZV9zZWNyZXRzIjp7fX0=
	stagedPayload := "eyJmaWxlX3NlY3JldHMiOltdLCJ2YXJpYWJsZV9zZWNyZXRzIjp7fX0="

	// Two checks in the child script:
	// 1. env — verifies the child does not inherit SCION_STAGED_SECRETS
	//    (already blocked by os.Unsetenv, but exercises the code path).
	// 2. /proc/$PPID/environ — verifies the re-exec actually purged the
	//    secret from the parent's kernel-level environ, which is the
	//    primary goal of the fix (os.Unsetenv alone does not clear /proc).
	cmd := buildTestInitCmd(binPath, tmpHome, stagedPayload,
		"sh", "-c",
		"env | grep SCION_STAGED_SECRETS && echo ENV_LEAKED || echo ENV_CLEAN; "+
			"if [ -r /proc/$PPID/environ ]; then "+
			"tr '\\0' '\\n' < /proc/$PPID/environ | grep -q SCION_STAGED_SECRETS && echo PROC_LEAKED || echo PROC_CLEAN; "+
			"else echo PROC_SKIP; fi")

	output, err := cmd.CombinedOutput()
	if err != nil {
		// init exits with the child's exit code; sh -c should exit 0
		t.Logf("Output:\n%s", output)
		t.Fatalf("sciontool init failed: %v", err)
	}

	outStr := string(output)
	if strings.Contains(outStr, "ENV_LEAKED") {
		t.Error("SCION_STAGED_SECRETS leaked to child process environment")
	}
	if !strings.Contains(outStr, "ENV_CLEAN") {
		t.Logf("Output:\n%s", outStr)
		t.Error("expected ENV_CLEAN in output, child may not have run correctly")
	}
	// Verify the re-exec actually purged /proc/<pid>/environ (the primary
	// goal of the fix — os.Unsetenv alone does not clear /proc).
	if strings.Contains(outStr, "PROC_LEAKED") {
		t.Error("SCION_STAGED_SECRETS persists in parent's /proc/<pid>/environ after re-exec")
	} else if strings.Contains(outStr, "PROC_CLEAN") {
		t.Logf("Confirmed: SCION_STAGED_SECRETS purged from parent's /proc/<pid>/environ")
	} else if strings.Contains(outStr, "PROC_SKIP") {
		t.Log("Could not read parent's /proc environ; /proc purge not verified in this run")
	}
}

// buildSciontool compiles sciontool for the current test and returns the
// path to the binary. It skips the test if the build fails.
func buildSciontool(t *testing.T) string {
	t.Helper()
	binPath := t.TempDir() + "/sciontool-test"

	repoRoot := findRepoRoot(t)
	cmd := exec.Command("go", "build", "-buildvcs=false", "-o", binPath, "./cmd/sciontool/")
	cmd.Dir = repoRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("failed to build sciontool: %v\n%s", err, out)
	}
	return binPath
}

// buildTestInitCmd creates an exec.Cmd for running sciontool init with a
// staged secrets payload and a specified child command.
func buildTestInitCmd(binPath, tmpHome, stagedPayload string, childArgs ...string) *exec.Cmd {
	args := append([]string{"init", "--"}, childArgs...)
	cmd := exec.Command(binPath, args...)
	cmd.Env = filterHubEnv(os.Environ())
	// Set the staged secrets env var
	cmd.Env = append(cmd.Env, "SCION_STAGED_SECRETS="+stagedPayload)
	cmd.Env = append(cmd.Env, "HOME="+tmpHome)
	return cmd
}
