//go:build unix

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

package trajectory

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
)

var (
	testSciontoolOnce sync.Once
	testSciontoolPath string
	testSciontoolErr  error
)

func buildTestSciontool(t *testing.T) string {
	t.Helper()
	testSciontoolOnce.Do(func() {
		dir, err := os.MkdirTemp("", "sciontool-norm-test-*")
		if err != nil {
			testSciontoolErr = err
			return
		}
		// Ensure dropped non-root UIDs (e.g. 65534 when tests run as root) can
		// traverse dir and execute the compiled sciontool binary.
		if err := os.Chmod(dir, 0o755); err != nil {
			testSciontoolErr = err
			return
		}
		bin := filepath.Join(dir, "sciontool")
		cmd := exec.Command("go", "build", "-buildvcs=false", "-o", bin, "../../../cmd/sciontool")
		out, err := cmd.CombinedOutput()
		if err != nil {
			testSciontoolErr = &buildErr{err: err, out: string(out)}
			return
		}
		if err := os.Chmod(bin, 0o755); err != nil {
			testSciontoolErr = err
			return
		}
		testSciontoolPath = bin
	})
	if testSciontoolErr != nil {
		t.Fatalf("build sciontool for sandbox tests: %v", testSciontoolErr)
	}
	return testSciontoolPath
}

type buildErr struct {
	err error
	out string
}

func (e *buildErr) Error() string { return e.err.Error() + ": " + e.out }

func findPython3(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found on PATH")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		t.Fatalf("abs python3 path: %v", err)
	}
	return abs
}

func newTestExecutor(t *testing.T) *SandboxExecutor {
	t.Helper()
	bin := buildTestSciontool(t)
	home := t.TempDir()
	cfg := SandboxExecutorConfig{
		HomeDir: home,
		SelfExe: bin,
	}
	if os.Geteuid() == 0 {
		if err := os.Chmod(home, 0o755); err != nil {
			t.Fatalf("chmod test home: %v", err)
		}
		cfg.WorkloadUID = 65534
		cfg.WorkloadGID = 65534
	} else {
		// Non-root test processes exercise the converter job container mode
		// (AllowCurrentNonRoot: true, no CAP_SETUID/CAP_SETGID).
		// Root credential-drop construction is verified directly in
		// TestSandboxExecutor_BuildCommand_SysProcAttr.
		cfg.AllowCurrentNonRoot = true
	}
	e, err := NewSandboxExecutor(cfg)
	if err != nil {
		t.Fatalf("NewSandboxExecutor: %v", err)
	}
	return e
}

func TestSandboxExecutor_BuildCommand_SysProcAttr(t *testing.T) {
	asRoot := func() int { return 0 }
	asNonRoot := func() int { return 1000 }

	// Fail closed on invalid UID/GID (including AllowCurrentNonRoot when root),
	// empty HomeDir, or relative SelfExe.
	for _, tc := range []struct {
		name string
		cfg  SandboxExecutorConfig
		euid func() int
	}{
		{"zero uid", SandboxExecutorConfig{HomeDir: "/home/scion", WorkloadUID: 0, WorkloadGID: 1000}, asRoot},
		{"negative uid", SandboxExecutorConfig{HomeDir: "/home/scion", WorkloadUID: -1, WorkloadGID: 1000}, asRoot},
		{"zero gid", SandboxExecutorConfig{HomeDir: "/home/scion", WorkloadUID: 1000, WorkloadGID: 0}, asRoot},
		{"negative gid", SandboxExecutorConfig{HomeDir: "/home/scion", WorkloadUID: 1000, WorkloadGID: -1}, asRoot},
		{"allow non-root but running as root with zero uid", SandboxExecutorConfig{HomeDir: "/home/scion", AllowCurrentNonRoot: true}, asRoot},
		{"non-root without AllowCurrentNonRoot and zero uid", SandboxExecutorConfig{HomeDir: "/home/scion"}, asNonRoot},
		{"empty homedir", SandboxExecutorConfig{HomeDir: "", WorkloadUID: 1000, WorkloadGID: 1000}, asRoot},
		{"relative selfExe", SandboxExecutorConfig{HomeDir: "/home/scion", WorkloadUID: 1000, WorkloadGID: 1000, SelfExe: "sciontool"}, asRoot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := newSandboxExecutorWithEUID(tc.cfg, tc.euid); err == nil {
				t.Errorf("newSandboxExecutorWithEUID(%+v) succeeded, want fail-closed error", tc.cfg)
			}
		})
	}

	// Root parent with AllowCurrentNonRoot=true and valid WorkloadUID/GID MUST still drop credentials.
	t.Run("root with AllowCurrentNonRoot and valid uid still drops credentials", func(t *testing.T) {
		e, err := newSandboxExecutorWithEUID(SandboxExecutorConfig{
			HomeDir:             "/home/scion",
			WorkloadUID:         1001,
			WorkloadGID:         1002,
			AllowCurrentNonRoot: true,
		}, asRoot)
		if err != nil {
			t.Fatalf("newSandboxExecutorWithEUID: %v", err)
		}
		cmd, err := e.buildCommand(context.Background(), NormalizeExecRequest{
			Command: []string{"/proc/self/exe", "internal", "trajectory-convert", "--harness", "claude"},
		})
		if err != nil {
			t.Fatalf("buildCommand: %v", err)
		}
		if cmd.SysProcAttr == nil || cmd.SysProcAttr.Credential == nil {
			t.Fatal("expected SysProcAttr.Credential to be set when running as root")
		}
		if cmd.SysProcAttr.Credential.Uid != 1001 || cmd.SysProcAttr.Credential.Gid != 1002 {
			t.Errorf("Credential = (%d, %d), want (1001, 1002)", cmd.SysProcAttr.Credential.Uid, cmd.SysProcAttr.Credential.Gid)
		}
	})

	// Non-root parent (e.g. converter job container) with AllowCurrentNonRoot=true omits Credential.
	t.Run("non-root with AllowCurrentNonRoot omits Credential", func(t *testing.T) {
		e, err := newSandboxExecutorWithEUID(SandboxExecutorConfig{
			HomeDir:             "/tmp",
			AllowCurrentNonRoot: true,
		}, asNonRoot)
		if err != nil {
			t.Fatalf("newSandboxExecutorWithEUID: %v", err)
		}
		cmd, err := e.buildCommand(context.Background(), NormalizeExecRequest{
			Command: []string{"/proc/self/exe", "internal", "trajectory-convert", "--harness", "claude"},
		})
		if err != nil {
			t.Fatalf("buildCommand: %v", err)
		}
		if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
			t.Fatal("expected SysProcAttr.Setpgid = true")
		}
		if cmd.SysProcAttr.Credential != nil {
			t.Errorf("expected Credential == nil in non-root job container mode, got %+v", cmd.SysProcAttr.Credential)
		}
	})

	execer, err := newSandboxExecutorWithEUID(SandboxExecutorConfig{
		HomeDir:     "/home/scion",
		WorkloadUID: 1001,
		WorkloadGID: 1002,
	}, asRoot)
	if err != nil {
		t.Fatalf("NewSandboxExecutor: %v", err)
	}

	// Refuse relative or empty command.
	if _, err := execer.buildCommand(context.Background(), NormalizeExecRequest{Command: nil}); err == nil {
		t.Error("expected error for empty command")
	}
	if _, err := execer.buildCommand(context.Background(), NormalizeExecRequest{Command: []string{"python3", "normalize.py"}}); err == nil {
		t.Error("expected error for relative command")
	}

	cmd, err := execer.buildCommand(context.Background(), NormalizeExecRequest{
		Command: []string{"/opt/scion/venv/bin/python3", "-I", "/home/scion/.scion/harness/normalize.py"},
	})
	if err != nil {
		t.Fatalf("buildCommand: %v", err)
	}

	if cmd.Path != "/proc/self/exe" {
		t.Errorf("cmd.Path = %q, want /proc/self/exe", cmd.Path)
	}
	wantArgs := []string{
		"/proc/self/exe",
		"internal", "normalize-exec",
		"--as-mib", strconv.Itoa(DefaultNormalizeMaxAddressSpaceMiB),
		"--cpu-seconds", strconv.Itoa(DefaultNormalizeCPUSeconds),
		"--",
		"/opt/scion/venv/bin/python3", "-I", "/home/scion/.scion/harness/normalize.py",
	}
	if !reflect.DeepEqual(cmd.Args, wantArgs) {
		t.Errorf("cmd.Args = %v, want %v", cmd.Args, wantArgs)
	}
	if cmd.Dir != "/" {
		t.Errorf("cmd.Dir = %q, want /", cmd.Dir)
	}
	if cmd.SysProcAttr == nil {
		t.Fatal("cmd.SysProcAttr = nil")
	}
	if !cmd.SysProcAttr.Setpgid {
		t.Error("cmd.SysProcAttr.Setpgid = false, want true")
	}
	if cmd.SysProcAttr.Credential == nil {
		t.Fatal("cmd.SysProcAttr.Credential = nil")
	}
	if cmd.SysProcAttr.Credential.Uid != 1001 || cmd.SysProcAttr.Credential.Gid != 1002 {
		t.Errorf("Credential = (%d, %d), want (1001, 1002)", cmd.SysProcAttr.Credential.Uid, cmd.SysProcAttr.Credential.Gid)
	}
	if cmd.SysProcAttr.Credential.Groups == nil {
		t.Error("Credential.Groups = nil, want non-nil slice (suppgroups pattern)")
	}
	wantEnv := BuildNormalizeEnv("/home/scion")
	if !reflect.DeepEqual(cmd.Env, wantEnv) {
		t.Errorf("cmd.Env mismatch: %s", testutil.DiffEnvSlices(wantEnv, cmd.Env))
	}
}

func TestSandboxExecutor_ExecHappyPathAndCleanEnv(t *testing.T) {
	t.Setenv("SCION_AGENT_TOKEN", "should-not-leak")
	t.Setenv("SCION_AUTH_TOKEN", "should-not-leak")
	t.Setenv("ANTHROPIC_API_KEY", "sk-should-not-leak")

	py := findPython3(t)
	e := newTestExecutor(t)

	script := `import json, os, sys
req = json.loads(sys.stdin.read())
print(json.dumps({"type": "echo", "req": req}))
print(json.dumps({"type": "env", "env": dict(os.environ)}))
sys.stderr.write("diag-line\n")
`
	res, err := e.Execute(context.Background(), NormalizeExecRequest{
		Command: []string{py, "-I", "-c", script},
		Input:   []byte(`{"interface_version":1,"harness":"claude"}`),
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("ExitCode = %d, stderr = %q", res.ExitCode, string(res.Stderr))
	}
	if res.TimedOut || res.StdoutExceeded || res.StderrTruncated {
		t.Errorf("unexpected flags: timedOut=%v stdoutExceeded=%v stderrTrunc=%v", res.TimedOut, res.StdoutExceeded, res.StderrTruncated)
	}
	if res.PeakRSSBytes <= 0 {
		t.Errorf("PeakRSSBytes = %d, want > 0", res.PeakRSSBytes)
	}
	if string(res.Stderr) != "diag-line\n" {
		t.Errorf("Stderr = %q, want %q", string(res.Stderr), "diag-line\n")
	}
	if len(res.StdoutLines) != 2 {
		t.Fatalf("len(StdoutLines) = %d, want 2", len(res.StdoutLines))
	}

	var envMsg struct {
		Type string            `json:"type"`
		Env  map[string]string `json:"env"`
	}
	if err := json.Unmarshal(res.StdoutLines[1], &envMsg); err != nil {
		t.Fatalf("unmarshal env line: %v", err)
	}
	for k := range envMsg.Env {
		if strings.HasPrefix(k, "SCION_") || k == "ANTHROPIC_API_KEY" {
			t.Errorf("secret/SCION env var leaked into normalizer: %s", k)
		}
	}
	wantEnv := map[string]string{
		"HOME":                    e.cfg.HomeDir,
		"LANG":                    "C.UTF-8",
		"PATH":                    NormalizeExecPath,
		"PYTHONNOUSERSITE":        "1",
		"PYTHONDONTWRITEBYTECODE": "1",
		"PYTHONSAFEPATH":          "1",
		"TZ":                      "UTC",
	}
	for k, want := range wantEnv {
		if got := envMsg.Env[k]; got != want {
			t.Errorf("env[%q] = %q, want %q", k, got, want)
		}
	}
}

func TestSandboxExecutor_ExecNonPythonBinary(t *testing.T) {
	e := newTestExecutor(t)
	res, err := e.Execute(context.Background(), NormalizeExecRequest{
		Command: []string{"/bin/sh", "-c", "echo ok"},
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("ExitCode = %d, stderr = %q", res.ExitCode, string(res.Stderr))
	}
	if len(res.StdoutLines) != 1 || string(res.StdoutLines[0]) != "ok" {
		t.Errorf("stdout = %q, want %q", res.StdoutLines, "ok")
	}
}

func TestSandboxExecutor_ExtraEnvAllowlist(t *testing.T) {
	e := newTestExecutor(t)

	// Disallowed keys and malformed values must be rejected.
	for _, tc := range []struct {
		name  string
		extra map[string]string
	}{
		{"SCION var", map[string]string{"SCION_AGENT_TOKEN": "tok"}},
		{"LD_PRELOAD", map[string]string{"LD_PRELOAD": "/tmp/evil.so"}},
		{"PATH override", map[string]string{"PATH": "/tmp"}},
		{"HOME override", map[string]string{"HOME": "/root"}},
		{"GODEBUG", map[string]string{"GODEBUG": "gctrace=1"}},
		{"empty value", map[string]string{"GOMEMLIMIT": ""}},
		{"newline in value", map[string]string{"GOMEMLIMIT": "512MiB\nEVIL=1"}},
	} {
		t.Run("reject "+tc.name, func(t *testing.T) {
			if _, err := e.Execute(context.Background(), NormalizeExecRequest{
				Command:  []string{"/bin/true"},
				ExtraEnv: tc.extra,
				Timeout:  5 * time.Second,
			}); err == nil {
				t.Errorf("Execute with ExtraEnv=%v succeeded, want rejection error", tc.extra)
			}
		})
	}

	// Allowed tuning keys (GOMEMLIMIT, GOGC) must be passed through.
	res, err := e.Execute(context.Background(), NormalizeExecRequest{
		Command:  []string{"/bin/sh", "-c", `echo "GOMEMLIMIT=$GOMEMLIMIT GOGC=$GOGC"`},
		ExtraEnv: map[string]string{"GOMEMLIMIT": "768MiB", "GOGC": "40"},
		Timeout:  10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("ExitCode = %d, stderr = %q", res.ExitCode, string(res.Stderr))
	}
	if len(res.StdoutLines) != 1 || string(res.StdoutLines[0]) != "GOMEMLIMIT=768MiB GOGC=40" {
		t.Errorf("stdout = %q, want %q", res.StdoutLines, "GOMEMLIMIT=768MiB GOGC=40")
	}
}

func TestSandboxExecutor_GoPayloadWithAS4096AndGOMEMLIMIT(t *testing.T) {
	e := newTestExecutor(t)
	bin := buildTestSciontool(t)
	res, err := e.Execute(context.Background(), NormalizeExecRequest{
		Command:  []string{bin, "version"},
		Limits:   NormalizeLimits{CPUSeconds: 10, MaxAddressSpaceMiB: 4096},
		ExtraEnv: map[string]string{"GOMEMLIMIT": "768MiB", "GOGC": "40"},
		Timeout:  10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("ExitCode = %d, stderr = %q", res.ExitCode, string(res.Stderr))
	}
	if len(res.StdoutLines) == 0 {
		t.Errorf("expected version output on stdout, got empty")
	}
}

func TestSandboxExecutor_ParentContextDeadlineNotTimedOut(t *testing.T) {
	e := newTestExecutor(t)
	parentCtx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	res, err := e.Execute(parentCtx, NormalizeExecRequest{
		Command: []string{"/bin/sh", "-c", "sleep 30"},
		Timeout: 10 * time.Second,
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Execute err = %v, want context.DeadlineExceeded", err)
	}
	if res != nil && res.TimedOut {
		t.Errorf("res.TimedOut = true, want false when caller context deadline fired before runner timeout")
	}
}

func parseSinglePIDLine(t *testing.T, lines [][]byte) int {
	t.Helper()
	if len(lines) == 0 {
		t.Fatalf("expected child PID on stdout, got no stdout lines")
	}
	raw := strings.TrimSpace(string(lines[0]))
	pid, err := strconv.Atoi(raw)
	if err != nil || pid <= 0 {
		t.Fatalf("expected positive child PID on stdout, got %q (err=%v)", raw, err)
	}
	return pid
}

func assertPIDGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("descendant pid %d survived after Execute returned", pid)
}

func TestSandboxExecutor_RLimitNofileAndCore(t *testing.T) {
	e := newTestExecutor(t)

	res, err := e.Execute(context.Background(), NormalizeExecRequest{
		Command: []string{"/bin/sh", "-c", `echo "nofile=$(ulimit -n) core=$(ulimit -c)"`},
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("ExitCode = %d, stderr = %q", res.ExitCode, string(res.Stderr))
	}
	if len(res.StdoutLines) != 1 || string(res.StdoutLines[0]) != "nofile=256 core=0" {
		t.Fatalf("stdout = %q, want %q", res.StdoutLines, "nofile=256 core=0")
	}

	// Verify the hard limit cannot be raised back above 256.
	resRaise, err := e.Execute(context.Background(), NormalizeExecRequest{
		Command: []string{"/bin/sh", "-c", "ulimit -Sn 512"},
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Execute raise: %v", err)
	}
	if resRaise.ExitCode == 0 {
		t.Fatalf("ulimit -Sn 512 unexpectedly succeeded; hard NOFILE cap did not hold")
	}
}

func TestSandboxExecutor_RLimitCPU(t *testing.T) {
	e := newTestExecutor(t)

	res, err := e.Execute(context.Background(), NormalizeExecRequest{
		Command: []string{"/bin/sh", "-c", "while :; do :; done"},
		Limits:  NormalizeLimits{CPUSeconds: 1, MaxAddressSpaceMiB: 512},
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.TimedOut {
		t.Fatalf("expected SIGXCPU before wall-clock timeout, got TimedOut=true")
	}
	if res.ExitCode == 0 {
		t.Fatalf("expected non-zero exit from CPU loop, got 0")
	}
	if res.Signal != syscall.SIGXCPU.String() {
		t.Errorf("Signal = %q, want %q (exit=%d, stderr=%q)", res.Signal, syscall.SIGXCPU.String(), res.ExitCode, string(res.Stderr))
	}
}

func TestSandboxExecutor_RLimitAS(t *testing.T) {
	py := findPython3(t)
	e := newTestExecutor(t)

	// Allocate 512 MiB under a 256 MiB RLIMIT_AS cap; Python must raise MemoryError.
	script := `import sys
try:
    _ = bytearray(512 * 1024 * 1024)
    print("ALLOC_SUCCEEDED")
    sys.exit(0)
except MemoryError:
    print("MEMORY_ERROR")
    sys.exit(42)
`
	res, err := e.Execute(context.Background(), NormalizeExecRequest{
		Command: []string{py, "-I", "-c", script},
		Limits:  NormalizeLimits{CPUSeconds: 10, MaxAddressSpaceMiB: 256},
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.ExitCode == 0 {
		t.Fatalf("allocation unexpectedly succeeded under RLIMIT_AS=256 MiB (stdout=%q)", res.StdoutLines)
	}
	if res.ExitCode == 42 && (len(res.StdoutLines) == 0 || string(res.StdoutLines[0]) != "MEMORY_ERROR") {
		t.Errorf("unexpected stdout on MemoryError: %q", res.StdoutLines)
	}
	if len(res.Stderr) != 0 {
		t.Errorf("Stderr = %q, want empty", string(res.Stderr))
	}
}

func TestSandboxExecutor_CleanStderrUnderRepeatedRLimitAS(t *testing.T) {
	e := newTestExecutor(t)

	// Repeatedly exercise the normalize-exec shim under tight RLIMIT_AS caps
	// (both default 1024 MiB and 256 MiB, with and without aggressive GOGC) to
	// catch any regression where a Go runtime thread allocates between lowering
	// RLIMIT_AS and execve and prints "fatal error: runtime: cannot allocate
	// memory" to stderr or aborts before exec.
	const iterations = 100
	for i := range iterations {
		asMiB := DefaultNormalizeMaxAddressSpaceMiB
		var extraEnv map[string]string
		if i%2 == 1 {
			asMiB = 256
			extraEnv = map[string]string{"GOGC": "40"}
		}
		res, err := e.Execute(context.Background(), NormalizeExecRequest{
			Command:  []string{"/bin/true"},
			Limits:   NormalizeLimits{CPUSeconds: 10, MaxAddressSpaceMiB: asMiB},
			ExtraEnv: extraEnv,
			Timeout:  10 * time.Second,
		})
		if err != nil {
			t.Fatalf("iteration %d (asMiB=%d): Execute: %v", i, asMiB, err)
		}
		if res.ExitCode != 0 {
			t.Fatalf("iteration %d (asMiB=%d): ExitCode = %d, stderr = %q", i, asMiB, res.ExitCode, string(res.Stderr))
		}
		if len(res.Stderr) != 0 {
			t.Fatalf("iteration %d (asMiB=%d): Stderr = %q, want empty", i, asMiB, string(res.Stderr))
		}
	}
}

func TestSandboxExecutor_RLimitFSIZE(t *testing.T) {
	e := newTestExecutor(t)

	dir := t.TempDir()
	if os.Geteuid() == 0 {
		// Allow dropped UID 65534 to create the file so failure is caused by
		// RLIMIT_FSIZE=0 rather than directory permissions.
		if err := os.Chmod(dir, 0o777); err != nil {
			t.Fatalf("chmod fsize temp dir: %v", err)
		}
	}
	target := filepath.Join(dir, "out.txt")
	res, err := e.Execute(context.Background(), NormalizeExecRequest{
		Command: []string{"/bin/sh", "-c", `printf x > "$1"`, "_", target},
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.ExitCode == 0 {
		t.Fatalf("file write unexpectedly succeeded under RLIMIT_FSIZE=0")
	}
	if info, statErr := os.Stat(target); statErr == nil && info.Size() != 0 {
		t.Errorf("target file size = %d, want 0 under RLIMIT_FSIZE=0", info.Size())
	}
}

func TestSandboxExecutor_TimeoutKillsProcessGroup(t *testing.T) {
	e := newTestExecutor(t)

	// Spawn a background child sleep process, print its PID, and wait so the
	// timeout kills the entire process group.
	start := time.Now()
	res, err := e.Execute(context.Background(), NormalizeExecRequest{
		Command: []string{"/bin/sh", "-c", "sleep 30 & echo $!; wait"},
		Timeout: 600 * time.Millisecond,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !res.TimedOut {
		t.Fatalf("TimedOut = false, want true (exit=%d, stderr=%q)", res.ExitCode, string(res.Stderr))
	}
	if elapsed > 5*time.Second {
		t.Errorf("timeout took %v, expected prompt process-group kill", elapsed)
	}
	childPID := parseSinglePIDLine(t, res.StdoutLines)
	assertPIDGone(t, childPID)
}

func TestSandboxExecutor_NormalExitKillsDescendants(t *testing.T) {
	t.Run("grandchild with stdio redirected away", func(t *testing.T) {
		e := newTestExecutor(t)
		res, err := e.Execute(context.Background(), NormalizeExecRequest{
			Command: []string{"/bin/sh", "-c", "sleep 30 >/dev/null 2>&1 </dev/null & echo $!"},
			Timeout: 10 * time.Second,
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if res.ExitCode != 0 {
			t.Fatalf("ExitCode = %d, want 0 (stderr=%q)", res.ExitCode, string(res.Stderr))
		}
		childPID := parseSinglePIDLine(t, res.StdoutLines)
		assertPIDGone(t, childPID)
	})

	t.Run("grandchild holding stdout surfaces ErrWaitDelay and is killed", func(t *testing.T) {
		e := newTestExecutor(t)
		res, err := e.Execute(context.Background(), NormalizeExecRequest{
			Command: []string{"/bin/sh", "-c", "sleep 30 & echo $!"},
			Timeout: 10 * time.Second,
		})
		if !errors.Is(err, exec.ErrWaitDelay) {
			t.Fatalf("Execute err = %v, want exec.ErrWaitDelay (res=%+v)", err, res)
		}
		if res == nil {
			t.Fatal("expected partial result alongside ErrWaitDelay")
		}
		childPID := parseSinglePIDLine(t, res.StdoutLines)
		assertPIDGone(t, childPID)
	})
}

func TestSandboxExecutor_NonRootBlocksProcPPID(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("PR_SET_DUMPABLE /proc/$PPID test is Linux-only")
	}
	if os.Geteuid() == 0 {
		t.Skip("non-root mode regression test requires non-root euid")
	}

	t.Setenv("SCION_PROC_CANARY", "secret-proc-canary-value")

	e := newTestExecutor(t)

	// Verify /proc/$PPID/environ returns EACCES (Permission denied) and does
	// not leak the parent's canary env var.
	resEnv, err := e.Execute(context.Background(), NormalizeExecRequest{
		Command: []string{"/bin/sh", "-c", `cat "/proc/$PPID/environ"`},
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Execute environ probe: %v", err)
	}
	if resEnv.ExitCode == 0 {
		t.Fatalf("child unexpectedly read /proc/$PPID/environ (stdout=%q)", resEnv.StdoutLines)
	}
	if !strings.Contains(strings.ToLower(string(resEnv.Stderr)), "permission denied") {
		t.Errorf("expected Permission denied (EACCES) reading /proc/$PPID/environ, got stderr=%q", string(resEnv.Stderr))
	}
	for _, line := range resEnv.StdoutLines {
		if strings.Contains(string(line), "secret-proc-canary-value") {
			t.Fatal("parent canary leaked via /proc/$PPID/environ")
		}
	}

	// Verify listing /proc/$PPID/fd also returns EACCES (Permission denied).
	resFD, err := e.Execute(context.Background(), NormalizeExecRequest{
		Command: []string{"/bin/sh", "-c", `ls "/proc/$PPID/fd"`},
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Execute fd probe: %v", err)
	}
	if resFD.ExitCode == 0 {
		t.Fatalf("child unexpectedly listed /proc/$PPID/fd (stdout=%q)", resFD.StdoutLines)
	}
	if !strings.Contains(strings.ToLower(string(resFD.Stderr)), "permission denied") {
		t.Errorf("expected Permission denied (EACCES) listing /proc/$PPID/fd, got stderr=%q", string(resFD.Stderr))
	}
}

func TestSandboxExecutor_OutputCaps(t *testing.T) {
	py := findPython3(t)

	t.Run("stdout line cap 1 MiB", func(t *testing.T) {
		e := newTestExecutor(t)
		script := `import sys; sys.stdout.write("a" * (1024 * 1024 + 64) + "\n"); sys.stdout.flush()`
		res, err := e.Execute(context.Background(), NormalizeExecRequest{
			Command: []string{py, "-I", "-c", script},
			Timeout: 10 * time.Second,
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if !res.StdoutExceeded {
			t.Errorf("StdoutExceeded = false, want true")
		}
	})

	t.Run("stdout total cap", func(t *testing.T) {
		e := newTestExecutor(t)
		e.maxStdoutTotalBytes = 32 * 1024
		script := `import sys
line = "x" * 1000 + "\n"
for _ in range(100):
    sys.stdout.write(line)
sys.stdout.flush()
`
		res, err := e.Execute(context.Background(), NormalizeExecRequest{
			Command: []string{py, "-I", "-c", script},
			Timeout: 10 * time.Second,
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if !res.StdoutExceeded {
			t.Errorf("StdoutExceeded = false, want true")
		}
	})

	t.Run("stderr truncated to 64 KiB", func(t *testing.T) {
		e := newTestExecutor(t)
		script := `import sys; sys.stderr.write("e" * (100 * 1024)); sys.stderr.flush()`
		res, err := e.Execute(context.Background(), NormalizeExecRequest{
			Command: []string{py, "-I", "-c", script},
			Timeout: 10 * time.Second,
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if res.ExitCode != 0 {
			t.Fatalf("ExitCode = %d, want 0", res.ExitCode)
		}
		if !res.StderrTruncated {
			t.Error("StderrTruncated = false, want true")
		}
		if len(res.Stderr) != MaxNormalizeStderrBytes {
			t.Errorf("len(Stderr) = %d, want %d", len(res.Stderr), MaxNormalizeStderrBytes)
		}
	})
}

func TestSandboxExecutor_UIDDrop(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("skipping live UID drop test: requires root (CAP_SETUID/CAP_SETGID); SysProcAttr construction is verified by TestSandboxExecutor_BuildCommand_SysProcAttr")
	}
	py := findPython3(t)
	bin := buildTestSciontool(t)
	home := t.TempDir()
	if err := os.Chmod(home, 0o755); err != nil {
		t.Fatalf("chmod test home: %v", err)
	}
	e, err := NewSandboxExecutor(SandboxExecutorConfig{
		HomeDir:     home,
		WorkloadUID: 65534,
		WorkloadGID: 65534,
		SelfExe:     bin,
	})
	if err != nil {
		t.Fatalf("NewSandboxExecutor: %v", err)
	}
	res, err := e.Execute(context.Background(), NormalizeExecRequest{
		Command: []string{py, "-I", "-c", "import os; print(os.getuid(), os.getgid())"},
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("ExitCode = %d, stderr = %q", res.ExitCode, string(res.Stderr))
	}
	if len(res.StdoutLines) != 1 || string(res.StdoutLines[0]) != "65534 65534" {
		t.Errorf("uid/gid output = %q, want %q", res.StdoutLines, "65534 65534")
	}
}

func TestSandboxExecutor_StreamingOneMillionLinesFlatMemory(t *testing.T) {
	awkPath, err := exec.LookPath("awk")
	if err != nil {
		t.Skip("awk not found on PATH")
	}
	absAwk, err := filepath.Abs(awkPath)
	if err != nil {
		t.Fatalf("abs awk path: %v", err)
	}

	e := newTestExecutor(t)

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	const wantLines = 1_000_000
	var gotLines int
	var totalBytes int64
	res, err := e.Execute(context.Background(), NormalizeExecRequest{
		Command: []string{
			absAwk,
			`BEGIN { for (i = 0; i < 1000000; i++) printf "{\"type\":\"step\",\"i\":%d,\"pad\":\"0123456789abcdef\"}\n", i }`,
		},
		Limits:              NormalizeLimits{CPUSeconds: 30, MaxAddressSpaceMiB: 1024},
		Timeout:             30 * time.Second,
		MaxStdoutTotalBytes: 256 << 20, // > 64 MiB default
		OnStdoutLine: func(line []byte) error {
			gotLines++
			totalBytes += int64(len(line))
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("ExitCode = %d, stderr = %q", res.ExitCode, string(res.Stderr))
	}
	if res.StdoutExceeded || res.TimedOut {
		t.Fatalf("unexpected flags: stdoutExceeded=%v timedOut=%v", res.StdoutExceeded, res.TimedOut)
	}
	if res.StdoutLines != nil {
		t.Errorf("expected res.StdoutLines == nil in streaming mode, got %d buffered lines", len(res.StdoutLines))
	}
	if gotLines != wantLines {
		t.Fatalf("gotLines = %d, want %d", gotLines, wantLines)
	}
	if totalBytes < 40<<20 {
		t.Fatalf("totalBytes = %d, expected > 40 MiB streamed", totalBytes)
	}

	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	// Buffering 1M lines (~47 MiB payload + 24 MiB slice headers) would retain
	// > 70 MiB on the heap; streaming should stay flat (< 16 MiB growth).
	if after.HeapAlloc > before.HeapAlloc+(16<<20) {
		t.Errorf("heap grew by %d bytes after streaming 1M lines (before=%d after=%d); expected flat memory (< 16 MiB)",
			after.HeapAlloc-before.HeapAlloc, before.HeapAlloc, after.HeapAlloc)
	}
}

func TestSandboxExecutor_StreamingHandlerErrorCancels(t *testing.T) {
	e := newTestExecutor(t)
	sentinel := errors.New("stop-streaming-now")

	var childPID int
	var seen int
	res, err := e.Execute(context.Background(), NormalizeExecRequest{
		Command: []string{"/bin/sh", "-c", "sleep 30 & echo $!; echo line2; wait"},
		Timeout: 10 * time.Second,
		OnStdoutLine: func(line []byte) error {
			seen++
			if seen == 1 {
				pid, convErr := strconv.Atoi(strings.TrimSpace(string(line)))
				if convErr != nil || pid <= 0 {
					return errors.New("bad pid line: " + string(line))
				}
				childPID = pid
				return nil
			}
			return sentinel
		},
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("Execute err = %v, want sentinel %v", err, sentinel)
	}
	if res == nil {
		t.Fatal("expected partial result alongside handler error")
	}
	if res.StdoutLines != nil {
		t.Errorf("expected res.StdoutLines == nil in streaming mode, got %d lines", len(res.StdoutLines))
	}
	if res.TimedOut || res.StdoutExceeded {
		t.Errorf("unexpected flags: timedOut=%v stdoutExceeded=%v", res.TimedOut, res.StdoutExceeded)
	}
	if childPID <= 0 {
		t.Fatal("never captured child PID before handler error")
	}
	assertPIDGone(t, childPID)
}

func TestSandboxExecutor_StreamingHandlerPanicRecovered(t *testing.T) {
	e := newTestExecutor(t)

	var childPID int
	var seen int
	res, err := e.Execute(context.Background(), NormalizeExecRequest{
		Command: []string{"/bin/sh", "-c", "sleep 30 & echo $!; echo trigger-panic; wait"},
		Timeout: 10 * time.Second,
		OnStdoutLine: func(line []byte) error {
			seen++
			if seen == 1 {
				pid, convErr := strconv.Atoi(strings.TrimSpace(string(line)))
				if convErr != nil || pid <= 0 {
					return errors.New("bad pid line: " + string(line))
				}
				childPID = pid
				return nil
			}
			panic("boom-in-handler")
		},
	})
	if err == nil || !strings.Contains(err.Error(), "boom-in-handler") {
		t.Fatalf("Execute err = %v, want recovered panic containing %q", err, "boom-in-handler")
	}
	if res == nil {
		t.Fatal("expected partial result alongside recovered handler panic")
	}
	if res.StdoutLines != nil {
		t.Errorf("expected res.StdoutLines == nil in streaming mode, got %d lines", len(res.StdoutLines))
	}
	if childPID <= 0 {
		t.Fatal("never captured child PID before handler panic")
	}
	assertPIDGone(t, childPID)
}

func TestSandboxExecutor_PerRequestMaxStdoutTotalBytes(t *testing.T) {
	e := newTestExecutor(t)

	if _, err := e.Execute(context.Background(), NormalizeExecRequest{
		Command:             []string{"/bin/true"},
		MaxStdoutTotalBytes: -1,
		Timeout:             5 * time.Second,
	}); err == nil {
		t.Fatal("expected error for negative MaxStdoutTotalBytes")
	}

	awkPath, err := exec.LookPath("awk")
	if err != nil {
		t.Skip("awk not found on PATH")
	}
	absAwk, err := filepath.Abs(awkPath)
	if err != nil {
		t.Fatalf("abs awk path: %v", err)
	}
	// Emits ~100 KiB of stdout (1000 lines of 100 chars + newline).
	emit100K := []string{absAwk, `BEGIN { s = sprintf("%0100d", 0); for (i = 0; i < 1000; i++) print s }`}

	t.Run("streaming cap exceeded cancels", func(t *testing.T) {
		var seen int
		res, err := e.Execute(context.Background(), NormalizeExecRequest{
			Command:             emit100K,
			MaxStdoutTotalBytes: 32 * 1024,
			Timeout:             10 * time.Second,
			OnStdoutLine: func(_ []byte) error {
				seen++
				return nil
			},
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if !res.StdoutExceeded {
			t.Errorf("StdoutExceeded = false, want true (seen=%d)", seen)
		}
		if res.StdoutLines != nil {
			t.Errorf("expected nil StdoutLines in streaming mode")
		}
	})

	t.Run("buffered cap exceeded cancels", func(t *testing.T) {
		res, err := e.Execute(context.Background(), NormalizeExecRequest{
			Command:             emit100K,
			MaxStdoutTotalBytes: 32 * 1024,
			Timeout:             10 * time.Second,
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if !res.StdoutExceeded {
			t.Errorf("StdoutExceeded = false, want true")
		}
	})

	t.Run("larger per-request cap succeeds", func(t *testing.T) {
		var seen int
		res, err := e.Execute(context.Background(), NormalizeExecRequest{
			Command:             emit100K,
			MaxStdoutTotalBytes: 256 * 1024,
			Timeout:             10 * time.Second,
			OnStdoutLine: func(_ []byte) error {
				seen++
				return nil
			},
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if res.ExitCode != 0 || res.StdoutExceeded {
			t.Fatalf("ExitCode=%d StdoutExceeded=%v, want (0, false)", res.ExitCode, res.StdoutExceeded)
		}
		if seen != 1000 {
			t.Errorf("seen = %d, want 1000", seen)
		}
	})
}

func TestSandboxExecutor_NoNewPrivsLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("PR_SET_NO_NEW_PRIVS /proc/self/status check is Linux-only")
	}
	e := newTestExecutor(t)
	// Run multiple iterations so any regression allowing Go scheduler thread
	// migration between PR_SET_NO_NEW_PRIVS and SYS_EXECVE fails
	// deterministically rather than intermittently.
	const iterations = 50
	for i := range iterations {
		res, err := e.Execute(context.Background(), NormalizeExecRequest{
			Command: []string{"/bin/sh", "-c", `grep "^NoNewPrivs:" /proc/self/status`},
			Timeout: 10 * time.Second,
		})
		if err != nil {
			t.Fatalf("iteration %d: Execute: %v", i, err)
		}
		if res.ExitCode != 0 {
			t.Fatalf("iteration %d: ExitCode = %d, stderr = %q", i, res.ExitCode, string(res.Stderr))
		}
		if len(res.StdoutLines) != 1 || strings.TrimSpace(string(res.StdoutLines[0])) != "NoNewPrivs:\t1" {
			t.Fatalf("iteration %d: stdout = %q, want %q", i, res.StdoutLines, "NoNewPrivs:\t1")
		}
	}
}

func TestCappedWriters_NoWritesAfterFinalize(t *testing.T) {
	t.Run("streaming OnStdoutLine never called after finalize", func(t *testing.T) {
		var finalized atomic.Bool
		var afterFinalize atomic.Bool
		w := newCappedLineWriter(MaxNormalizeStdoutLineBytes, MaxNormalizeStdoutTotalBytes, func(_ []byte) error {
			if finalized.Load() {
				afterFinalize.Store(true)
			}
			return nil
		}, nil)

		stop := make(chan struct{})
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				payload := []byte("line-payload\n")
				for {
					select {
					case <-stop:
						return
					default:
						_, _ = w.Write(payload)
					}
				}
			}()
		}

		time.Sleep(10 * time.Millisecond)
		_, _, _ = w.finalize()
		finalized.Store(true)
		time.Sleep(10 * time.Millisecond)
		close(stop)
		wg.Wait()

		if afterFinalize.Load() {
			t.Fatal("OnStdoutLine was invoked after finalize() returned")
		}
	})

	t.Run("buffered lines and stderr buffer immutable after finalize", func(t *testing.T) {
		w := newCappedLineWriter(MaxNormalizeStdoutLineBytes, MaxNormalizeStdoutTotalBytes, nil, nil)
		b := newCappedBuffer(MaxNormalizeStderrBytes)

		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_, _ = w.Write([]byte("buffered\n"))
				}
			}
		}()
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_, _ = b.Write([]byte("err-chunk\n"))
				}
			}
		}()

		time.Sleep(10 * time.Millisecond)
		lines, _, _ := w.finalize()
		stderr, _ := b.result()
		wantLines := len(lines)
		wantStderr := len(stderr)

		time.Sleep(10 * time.Millisecond)
		close(stop)
		wg.Wait()

		if len(lines) != wantLines {
			t.Fatalf("buffered lines mutated after finalize: got %d, want %d", len(lines), wantLines)
		}
		if len(stderr) != wantStderr {
			t.Fatalf("stderr mutated after result: got %d, want %d", len(stderr), wantStderr)
		}
	})

	t.Run("live ErrWaitDelay streaming does not invoke handler after Execute returns", func(t *testing.T) {
		e := newTestExecutor(t)
		var returned atomic.Bool
		var calledAfterReturn atomic.Bool
		var pidVal atomic.Int64

		_, err := e.Execute(context.Background(), NormalizeExecRequest{
			Command: []string{"/bin/sh", "-c", `(echo $$; while :; do echo late; sleep 0.05; done) &`},
			Timeout: 10 * time.Second,
			OnStdoutLine: func(line []byte) error {
				if returned.Load() {
					calledAfterReturn.Store(true)
				}
				if pidVal.Load() == 0 {
					if pid, convErr := strconv.Atoi(strings.TrimSpace(string(line))); convErr == nil && pid > 0 {
						pidVal.Store(int64(pid))
					}
				}
				return nil
			},
		})
		returned.Store(true)
		if !errors.Is(err, exec.ErrWaitDelay) {
			t.Fatalf("Execute err = %v, want exec.ErrWaitDelay", err)
		}
		time.Sleep(50 * time.Millisecond)
		if calledAfterReturn.Load() {
			t.Fatal("OnStdoutLine was invoked after Execute returned on ErrWaitDelay")
		}
		if pid := int(pidVal.Load()); pid > 0 {
			assertPIDGone(t, pid)
		}
	})
}

func TestSandboxExecutor_WorkDirSetsHomeTmpdirAndCwd(t *testing.T) {
	e := newTestExecutor(t)
	workDir := t.TempDir()

	cmd, err := e.buildCommand(context.Background(), NormalizeExecRequest{
		Command: []string{"/bin/true"},
		WorkDir: workDir,
	})
	if err != nil {
		t.Fatalf("buildCommand with WorkDir: %v", err)
	}
	if cmd.Dir != workDir {
		t.Errorf("cmd.Dir = %q, want %q", cmd.Dir, workDir)
	}
	var gotHome, gotTmp string
	for _, kv := range cmd.Env {
		if v, ok := strings.CutPrefix(kv, "HOME="); ok {
			gotHome = v
		}
		if v, ok := strings.CutPrefix(kv, "TMPDIR="); ok {
			gotTmp = v
		}
	}
	if gotHome != workDir {
		t.Errorf("HOME = %q, want %q", gotHome, workDir)
	}
	if gotTmp != workDir {
		t.Errorf("TMPDIR = %q, want %q", gotTmp, workDir)
	}

	// Empty WorkDir preserves legacy "/" cwd and SandboxExecutorConfig.HomeDir.
	cmdDefault, err := e.buildCommand(context.Background(), NormalizeExecRequest{
		Command: []string{"/bin/true"},
	})
	if err != nil {
		t.Fatalf("buildCommand default: %v", err)
	}
	if cmdDefault.Dir != "/" {
		t.Errorf("default cmd.Dir = %q, want /", cmdDefault.Dir)
	}

	// Relative or newline-containing WorkDir is rejected.
	for _, bad := range []string{"relative/dir", "/tmp/bad\nline"} {
		if _, err := e.buildCommand(context.Background(), NormalizeExecRequest{
			Command: []string{"/bin/true"},
			WorkDir: bad,
		}); err == nil {
			t.Errorf("expected error for invalid WorkDir %q", bad)
		}
	}
}
