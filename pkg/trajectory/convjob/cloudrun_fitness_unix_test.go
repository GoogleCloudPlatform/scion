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

package convjob

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/trajectory"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
)

// TestCloudRunFitness_NonRootReadOnlyCwdAndWorkDir exercises the full
// `sciontool trajectory convert` process tree (parent -> SandboxExecutor ->
// `internal normalize-exec` -> `--single-run` -> SandboxExecutor ->
// `internal normalize-exec` -> `internal trajectory-convert --harness claude`)
// under conditions mirroring a non-root, read-only-rootfs Cloud Run gen2 Job
// container:
//   - non-root UID (AllowCurrentNonRoot path, PR_SET_DUMPABLE=0, no setuid/setgroups)
//   - read-only working directory, read-only HOME, read-only TMPDIR
//   - only `--work-dir` writable (representing Cloud Run's in-memory /tmp)
//   - sensitive ambient env vars present in the parent (scrubbed in children)
//
// Also verifies that spool directories under `--work-dir` are cleaned up after
// the run and that `--max-address-space-mib` > `--single-run-max-address-space-mib`
// exits with code 1.
func TestCloudRunFitness_NonRootReadOnlyCwdAndWorkDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("Cloud Run non-root fitness test requires non-root euid")
	}

	binDir := t.TempDir()
	sciontoolBin := filepath.Join(binDir, "sciontool")
	buildTool := exec.Command("go", "build", "-buildvcs=false", "-o", sciontoolBin, "../../../cmd/sciontool")
	if out, err := buildTool.CombinedOutput(); err != nil {
		t.Fatalf("build sciontool: %v\n%s", err, out)
	}

	alphaBytes, err := os.ReadFile(filepath.Join("..", "convert", "claude", "testdata", "sess-alpha.jsonl"))
	if err != nil {
		t.Fatalf("read sess-alpha.jsonl fixture: %v", err)
	}

	const hubID = "hub-cloudrun-fit"
	storageRoot := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: storageRoot})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-cr", agentID: "agent-cr", runID: "run-cr",
		harness: "claude", relPath: ".claude/projects/-workspace/sess-alpha.jsonl",
		generation: 0, byteStart: 0, raw: alphaBytes, committedAt: tCommit, v2: true,
	})

	// Simulate a read-only rootfs for cwd, HOME, and TMPDIR; only workDir is writable.
	roDir := filepath.Join(t.TempDir(), "ro-rootfs")
	if err := os.MkdirAll(roDir, 0o755); err != nil {
		t.Fatalf("mkdir roDir: %v", err)
	}
	if err := os.Chmod(roDir, 0o555); err != nil {
		t.Fatalf("chmod roDir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDir, 0o755) })

	workDir := filepath.Join(t.TempDir(), "work")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatalf("mkdir workDir: %v", err)
	}

	baseEnv := []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + roDir,
		"TMPDIR=" + roDir,
		"SCION_HUB_TOKEN=must-not-leak-to-converter",
		"GOOGLE_API_KEY=must-not-leak-to-converter",
	}

	// 1. Happy path: non-root, read-only cwd/HOME/TMPDIR, writable --work-dir.
	cmd := exec.Command(
		sciontoolBin, "trajectory", "convert",
		"--storage", "file://"+filepath.Join(storageRoot, hubID),
		"--work-dir", workDir,
		"--settle", "0s",
		"--format", "json",
	)
	cmd.Dir = roDir
	cmd.Env = baseEnv
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("cloud-run fitness convert failed: %v\nstderr:\n%s\nstdout:\n%s",
			err, stderr.String(), stdout.String())
	}

	var sum Summary
	if err := json.Unmarshal(stdout.Bytes(), &sum); err != nil {
		t.Fatalf("unmarshal JSON summary: %v\n%s", err, stdout.String())
	}
	if sum.ConvertedRuns != 1 || sum.ParseFailedRuns != 0 || sum.ExitCode() != ExitCodeOK {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	if len(sum.Runs) != 1 || sum.Runs[0].ChildPeakRSSBytes <= 0 || sum.Runs[0].PeakRSSBytes <= 0 {
		t.Fatalf("expected non-zero child and converter peak RSS from real sandbox, got %+v", sum.Runs)
	}

	// Verify zero leftover spool directories in workDir (critical on Cloud Run
	// gen2 where /tmp is in-memory tmpfs).
	entries, err := os.ReadDir(workDir)
	if err != nil {
		t.Fatalf("readdir workDir: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "scion-conv-") {
			t.Errorf("leftover spool directory in --work-dir after run: %s", e.Name())
		}
	}

	// Verify read-only directory remained untouched.
	roEntries, err := os.ReadDir(roDir)
	if err != nil {
		t.Fatalf("readdir roDir: %v", err)
	}
	if len(roEntries) != 0 {
		t.Errorf("expected read-only dir to remain empty, found %d entries", len(roEntries))
	}

	// 2. Verify SandboxExecutor scrubs ambient sensitive env vars under
	// AllowCurrentNonRoot.
	envBin, err := exec.LookPath("env")
	if err != nil {
		t.Fatalf("LookPath(env): %v", err)
	}
	t.Setenv("SCION_HUB_TOKEN", "must-not-leak-to-converter")
	t.Setenv("GOOGLE_API_KEY", "must-not-leak-to-converter")
	sbExec, err := trajectory.NewSandboxExecutor(trajectory.SandboxExecutorConfig{
		HomeDir:             workDir,
		AllowCurrentNonRoot: true,
		SelfExe:             sciontoolBin,
	})
	if err != nil {
		t.Fatalf("NewSandboxExecutor: %v", err)
	}
	envRes, err := sbExec.Execute(context.Background(), trajectory.NormalizeExecRequest{
		Command: []string{envBin},
		Limits: trajectory.NormalizeLimits{
			CPUSeconds:         10,
			MaxAddressSpaceMiB: 512,
		},
		Timeout: 10 * time.Second,
	})
	if err != nil || envRes.ExitCode != 0 {
		t.Fatalf("sandbox env check failed: err=%v res=%+v", err, envRes)
	}
	var childEnvLines []string
	for _, line := range envRes.StdoutLines {
		childEnvLines = append(childEnvLines, string(line))
	}
	childEnv := strings.Join(childEnvLines, "\n")
	if strings.Contains(childEnv, "SCION_HUB_TOKEN") || strings.Contains(childEnv, "GOOGLE_API_KEY") || strings.Contains(childEnv, "must-not-leak") {
		t.Fatalf("ambient secrets leaked into sandboxed child environment (keys: %v)", testutil.EnvSliceKeys(strings.Split(strings.TrimSpace(childEnv), "\n")))
	}

	// 3. CLI exit code check: --max-address-space-mib above
	// --single-run-max-address-space-mib must exit 1 with an explicit error.
	badCmd := exec.Command(
		sciontoolBin, "trajectory", "convert",
		"--storage", "file://"+filepath.Join(storageRoot, hubID),
		"--max-address-space-mib", "8192",
		"--single-run-max-address-space-mib", "6144",
	)
	badCmd.Dir = roDir
	badCmd.Env = baseEnv
	var badOut, badErr bytes.Buffer
	badCmd.Stdout = &badOut
	badCmd.Stderr = &badErr
	err = badCmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != ExitCodeFatal {
		t.Fatalf("expected exit code %d, got err=%v\nstderr=%s", ExitCodeFatal, err, badErr.String())
	}
	if !strings.Contains(badErr.String(), "--max-address-space-mib") || !strings.Contains(badErr.String(), "--single-run-max-address-space-mib") {
		t.Fatalf("expected explicit rlimit usage error in stderr, got: %s", badErr.String())
	}
}
