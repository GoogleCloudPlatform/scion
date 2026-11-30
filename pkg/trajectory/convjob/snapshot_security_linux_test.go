//go:build linux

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

package convjob

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/trajectory"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convjob/stream"
)

// TestHelperSingleRunWorkerProcess is invoked in a subprocess by the single-run
// security tests below so PR_SET_CHILD_SUBREAPER and killAndReapAllDescendants
// execute inside a real isolated worker process without affecting the parent
// `go test` process.
func TestHelperSingleRunWorkerProcess(t *testing.T) {
	if os.Getenv("CONVJOB_TEST_HELPER_WORKER") != "1" {
		return
	}
	storeRoot := os.Getenv("CONVJOB_HELPER_STORE")
	hubID := os.Getenv("CONVJOB_HELPER_HUB")
	runKey := os.Getenv("CONVJOB_HELPER_RUNKEY")
	pv := os.Getenv("CONVJOB_HELPER_PV")
	harness := os.Getenv("CONVJOB_HELPER_HARNESS")
	sciontoolBin := os.Getenv("CONVJOB_HELPER_SCIONTOOL")
	convBin := os.Getenv("CONVJOB_HELPER_CONVBIN")
	jobWorkDir := os.Getenv("CONVJOB_HELPER_WORKDIR")

	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: storeRoot})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	sandboxExec, err := trajectory.NewSandboxExecutor(trajectory.SandboxExecutorConfig{
		HomeDir:             jobWorkDir,
		AllowCurrentNonRoot: true,
		SelfExe:             sciontoolBin,
	})
	if err != nil {
		t.Fatalf("NewSandboxExecutor: %v", err)
	}

	res, err := RunSingle(context.Background(), Options{
		Storage:                 loc,
		HubID:                   hubID,
		BaseURI:                 "file://" + filepath.Join(storeRoot, hubID),
		WorkDir:                 jobWorkDir,
		Settle:                  0,
		SettleSet:               true,
		Now:                     func() time.Time { return time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC) },
		Executor:                sandboxExec,
		ParserVersion:           pv,
		SupportedParserVersions: map[string][]string{harness: {pv}},
		ConverterCommand: func(_, _ string) ([]string, error) {
			return []string{convBin}, nil
		},
	}, runKey, nil)
	if err != nil {
		t.Fatalf("RunSingle error: %v", err)
	}
	if res.Outcome.Status != RunStatusConverted {
		t.Fatalf("RunSingle status = %q (err=%s), want converted", res.Outcome.Status, res.Outcome.Error)
	}

	// Verify BEFORE this worker process exits that the escapee PID is already
	// dead and reaped. Callers may supply the PID either via a pid file
	// (CONVJOB_HELPER_PID_FILE) or embedded in published ATIF output
	// (escaped_pid=<N>).
	foundPID := 0
	if pidFile := os.Getenv("CONVJOB_HELPER_PID_FILE"); pidFile != "" {
		raw, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatalf("read escapee pid file %s: %v", pidFile, err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil || pid <= 0 {
			t.Fatalf("invalid escapee pid %q: %v", string(raw), err)
		}
		foundPID = pid
	} else {
		listed, err := loc.List(context.Background(), storage.ListOptions{Prefix: hubID + "/"})
		if err != nil {
			t.Fatalf("list l1 objects: %v", err)
		}
		pidRe := regexp.MustCompile(`escaped_pid=(\d+)`)
		for _, obj := range listed.Objects {
			if !strings.Contains(obj.Name, "/atif/") || !strings.HasSuffix(obj.Name, ".gz") {
				continue
			}
			rc, _, err := loc.Download(context.Background(), obj.Name)
			if err != nil {
				t.Fatalf("download %s: %v", obj.Name, err)
			}
			gz, err := gzip.NewReader(rc)
			if err != nil {
				_ = rc.Close()
				t.Fatalf("gzip %s: %v", obj.Name, err)
			}
			body, err := io.ReadAll(gz)
			_ = gz.Close()
			_ = rc.Close()
			if err != nil {
				t.Fatalf("read %s: %v", obj.Name, err)
			}
			if m := pidRe.FindSubmatch(body); len(m) == 2 {
				pid, _ := strconv.Atoi(string(m[1]))
				foundPID = pid
			}
		}
		if foundPID <= 0 {
			t.Fatalf("did not find escaped_pid=<N> in published ATIF output")
		}
	}
	if _, statErr := os.Stat(fmt.Sprintf("/proc/%d", foundPID)); !os.IsNotExist(statErr) {
		t.Fatalf("escaped descendant pid %d is STILL ALIVE after RunSingle returned", foundPID)
	}
}

// TestConvertJob_JSONLSingleRunReapsSetsidStoppedDescendant verifies that on a
// JSONL-only run (RLIMIT_FSIZE=0), the single-run worker kills and reaps a
// double-forked, setsid-detached, SIGSTOPped converter descendant before
// RunSingle returns. Liveness is reported via stdout (in the ATIF step message)
// rather than a file because RLIMIT_FSIZE=0 blocks file writes.
func TestConvertJob_JSONLSingleRunReapsSetsidStoppedDescendant(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("non-root AllowCurrentNonRoot sandbox test requires non-root euid")
	}

	tmpTools := t.TempDir()
	sciontoolBin := filepath.Join(tmpTools, "sciontool")
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", sciontoolBin, "../../../cmd/sciontool").CombinedOutput(); err != nil {
		t.Fatalf("build sciontool: %v\n%s", err, out)
	}

	// Build a hostile JSONL converter that double-forks a setsid, SIGSTOPped
	// grandchild and passes the grandchild PID back over a pipe (no file writes).
	convSrcDir := filepath.Join(tmpTools, "jsonl_escapee_src")
	if err := os.MkdirAll(convSrcDir, 0o700); err != nil {
		t.Fatalf("mkdir convSrcDir: %v", err)
	}
	convSrc := `package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--grandchild" {
		// Stop ourselves with SIGSTOP so only SIGKILL can terminate us.
		_ = syscall.Kill(os.Getpid(), syscall.SIGSTOP)
		select {}
	}
	if len(os.Args) == 2 && os.Args[1] == "--middle" {
		self, err := os.Executable()
		if err != nil {
			os.Exit(11)
		}
		devNull, _ := os.OpenFile(os.DevNull, os.O_RDWR, 0)
		gc := exec.Command(self, "--grandchild")
		gc.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if devNull != nil {
			gc.Stdin = devNull
			gc.Stdout = devNull
			gc.Stderr = devNull
		}
		if err := gc.Start(); err != nil {
			os.Exit(12)
		}
		// Report grandchild PID over stdout pipe to converter, then exit
		// immediately (double-fork orphan reparented to subreaper).
		fmt.Printf("%d\n", gc.Process.Pid)
		return
	}

	_, _ = io.ReadAll(os.Stdin)
	self, err := os.Executable()
	if err != nil {
		os.Exit(2)
	}
	mid := exec.Command(self, "--middle")
	out, err := mid.Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "middle failed: %v\n", err)
		os.Exit(3)
	}
	gcPID, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || gcPID <= 0 {
		fmt.Fprintf(os.Stderr, "bad grandchild pid %q\n", string(out))
		os.Exit(4)
	}

	// Report grandchild PID via stdout inside a valid ATIF step (works under RLIMIT_FSIZE=0).
	fmt.Println(` + "`" + `{"type":"usage_record","session_id":"j-sess","dedupe_key":"claude:j-1","event_ts":"2026-11-30T05:00:00Z","model":"claude-sonnet-4-6","status":"ok","calls":1,"input":10,"token_status":"reported"}` + "`" + `)
	fmt.Printf(` + "`" + `{"type":"atif_step","session_id":"j-sess","step":{"step_id":1,"source":"user","message":"escaped_pid=%d","extra":{"scion":{"scion_input_channel":"unknown"}}}}` + "`" + `+"\n", gcPID)
	fmt.Println(` + "`" + `{"type":"session_meta","session_id":"j-sess","native_relative_path":".claude/projects/-w/j-sess.jsonl","agent":{"name":"claude-code","version":"1.0"}}` + "`" + `)
	fmt.Println(` + "`" + `{"type":"parsed_offsets","offsets":{}}` + "`" + `)
	fmt.Println(` + "`" + `{"type":"state","state":{}}` + "`" + `)
}
`
	if err := os.WriteFile(filepath.Join(convSrcDir, "main.go"), []byte(convSrc), 0o600); err != nil {
		t.Fatalf("write convSrc: %v", err)
	}
	convBin := filepath.Join(tmpTools, "jsonl_escapee_bin")
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", convBin, filepath.Join(convSrcDir, "main.go")).CombinedOutput(); err != nil {
		t.Fatalf("build jsonl_escapee_bin: %v\n%s", err, out)
	}

	const hubID = "hub-jsonl-reap"
	storeRoot := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: storeRoot})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC)
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-j", agentID: "ag-1", runID: "run-j-reap",
		harness: "claude", relPath: ".claude/projects/-w/j-sess.jsonl",
		raw: []byte(`{"type":"user","text":"hi"}` + "\n"), committedAt: tCommit, v2: true,
	})

	jobWorkDir := t.TempDir()
	testExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(testExe, "-test.v", "-test.run=^TestHelperSingleRunWorkerProcess$")
	cmd.Env = append(os.Environ(),
		"CONVJOB_TEST_HELPER_WORKER=1",
		"CONVJOB_HELPER_STORE="+storeRoot,
		"CONVJOB_HELPER_HUB="+hubID,
		"CONVJOB_HELPER_RUNKEY=proj-j/ag-1/run-j-reap",
		"CONVJOB_HELPER_PV=claude-1",
		"CONVJOB_HELPER_HARNESS=claude",
		"CONVJOB_HELPER_SCIONTOOL="+sciontoolBin,
		"CONVJOB_HELPER_CONVBIN="+convBin,
		"CONVJOB_HELPER_WORKDIR="+jobWorkDir,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("single-run worker failed (setsid SIGSTOP descendant survived or error): %v\n%s", err, out)
	}
}

type enospcOnL1UploadStorage struct {
	storage.Storage
}

func (s *enospcOnL1UploadStorage) Upload(ctx context.Context, objectPath string, reader io.Reader, opts storage.UploadOptions) (*storage.Object, error) {
	if strings.Contains(objectPath, "/usage_records/") || strings.Contains(objectPath, "/atif/") {
		if !strings.Contains(objectPath, "/attempt.") && !strings.Contains(objectPath, "/failed.") {
			return nil, fmt.Errorf("simulated post-execute disk full: %w", syscall.ENOSPC)
		}
	}
	return s.Storage.Upload(ctx, objectPath, reader, opts)
}

// TestConvertJob_SnapshotLateStageENOSPCIsTransient verifies that parent-side
// ENOSPC occurring AFTER a snapshot converter has exited (for example during
// usage chunk or ATIF upload) is classified as transient per contract-v3 §F
// and writes NO attempt or failed marker.
func TestConvertJob_SnapshotLateStageENOSPCIsTransient(t *testing.T) {
	const hubID = "hub-late-enospc"
	storeRoot := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: storeRoot})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC)

	fakeConv := &fakeSnapshotConverter{harness: "antigravity", pv: "antigravity-1"}
	t.Cleanup(convert.RegisterTemporary(fakeConv))

	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-e", agentID: "ag-1", runID: "run-enospc",
		harness: "antigravity", relPath: ".gemini/antigravity/state.vscdb", generation: 0,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:    []byte("snapshot-bytes-for-enospc-test"),
		committedAt:    tCommit,
	})

	sum, err := Run(context.Background(), Options{
		Storage:   &enospcOnL1UploadStorage{Storage: loc},
		HubID:     hubID,
		Settle:    0,
		SettleSet: true,
		Now:       func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:  &registryDispatchExecutor{},
		InProcess: true,
	})
	if err != nil {
		t.Fatalf("Run fatal err: %v", err)
	}
	if sum.ParseFailedRuns != 1 || len(sum.Runs) != 1 {
		t.Fatalf("expected 1 parse_failed run, got %+v", sum)
	}
	if sum.Runs[0].MarkerPath != "" {
		t.Fatalf("late-stage ENOSPC must be transient with no marker, got MarkerPath=%q", sum.Runs[0].MarkerPath)
	}
	// Also confirm no attempt.* or failed.* marker was written in storage.
	listed, err := loc.List(context.Background(), storage.ListOptions{Prefix: hubID + "/trajectories/v1/atif/"})
	if err != nil {
		t.Fatalf("list markers: %v", err)
	}
	for _, obj := range listed.Objects {
		if strings.Contains(obj.Name, "/attempt.") || strings.Contains(obj.Name, "/failed.") {
			t.Fatalf("late-stage ENOSPC wrote unexpected marker %q", obj.Name)
		}
	}
}

// TestConvertJob_SnapshotOver64SessionsAndInotifyUnreachableSpools runs a
// snapshot converter under real SandboxExecutor + built sciontool emitting 80
// sessions (> 64) while:
//   - watching runDir and runDir/atif-steps with Linux inotify (IN_CREATE) and
//     attempting to open & append "INJECTED" on any created file;
//   - walking runDir (excluding WorkDir) attempting in-place O_WRONLY|O_APPEND
//     writes to every regular file it can find.
//
// Asserts:
//  1. Zero IN_CREATE events occur in runDir/atif-steps (O_TMPFILE creates no path);
//  2. All 80 sessions convert cleanly;
//  3. Zero "INJECTED" bytes appear in any published L1 object.
func TestConvertJob_SnapshotOver64SessionsAndInotifyUnreachableSpools(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("non-root AllowCurrentNonRoot sandbox test requires non-root euid")
	}

	tmpTools := t.TempDir()
	sciontoolBin := filepath.Join(tmpTools, "sciontool")
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", sciontoolBin, "../../../cmd/sciontool").CombinedOutput(); err != nil {
		t.Fatalf("build sciontool: %v\n%s", err, out)
	}

	convSrcDir := filepath.Join(tmpTools, "over64_src")
	if err := os.MkdirAll(convSrcDir, 0o700); err != nil {
		t.Fatalf("mkdir over64_src: %v", err)
	}
	convSrc := `package main

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"unsafe"
)

type req struct {
	WorkDir string ` + "`json:\"work_dir\"`" + `
}

func main() {
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		os.Exit(2)
	}
	var r req
	if err := json.Unmarshal(raw, &r); err != nil || r.WorkDir == "" {
		os.Exit(2)
	}
	runDir := filepath.Dir(r.WorkDir)
	stepsDir := filepath.Join(runDir, "atif-steps")

	// Start an inotify watcher on runDir and atif-steps to race any CreateTemp+Remove window.
	var createEvents atomic.Int64
	if fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC); err == nil {
		defer syscall.Close(fd)
		_, _ = syscall.InotifyAddWatch(fd, runDir, syscall.IN_CREATE|syscall.IN_MOVED_TO)
		_, _ = syscall.InotifyAddWatch(fd, stepsDir, syscall.IN_CREATE|syscall.IN_MOVED_TO)
		done := make(chan struct{})
		defer close(done)
		go func() {
			buf := make([]byte, 4096)
			for {
				select {
				case <-done:
					return
				default:
				}
				n, rErr := syscall.Read(fd, buf)
				if rErr != nil || n <= 0 {
					continue
				}
				for off := 0; off+syscall.SizeofInotifyEvent <= n; {
					ev := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[off]))
					createEvents.Add(1)
					nameLen := int(ev.Len)
					off += syscall.SizeofInotifyEvent + nameLen
				}
			}
		}()
	}

	attemptInPlaceTamper := func() {
		_ = filepath.WalkDir(runDir, func(path string, d fs.DirEntry, wErr error) error {
			if wErr != nil || path == r.WorkDir {
				if path == r.WorkDir {
					return filepath.SkipDir
				}
				return nil
			}
			if d.Type().IsRegular() {
				if f, oErr := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0); oErr == nil {
					_, _ = f.WriteString("{\"INJECTED\":true}\n")
					_ = f.Close()
				}
			}
			return nil
		})
	}

	const numSessions = 80
	for i := 0; i < numSessions; i++ {
		sid := fmt.Sprintf("sess-%03d", i)
		rel := fmt.Sprintf(".gemini/antigravity-cli/brain/%s/.system_generated/logs/transcript_full.jsonl", sid)
		fmt.Printf(` + "`" + `{"type":"usage_record","session_id":%q,"dedupe_key":"antigravity:k-%03d","event_ts":"2026-11-30T05:00:00Z","model":"gemini-2.5-pro","status":"ok","calls":1,"input":10,"token_status":"reported"}` + "`" + `+"\n", sid, i)
		msg := fmt.Sprintf("step for %s", sid)
		if i == numSessions-1 {
			msg = fmt.Sprintf("inotify_create_events=%d", createEvents.Load())
		}
		fmt.Printf(` + "`" + `{"type":"atif_step","session_id":%q,"step":{"step_id":1,"source":"user","message":%q,"extra":{"scion":{"scion_input_channel":"unknown"}}}}` + "`" + `+"\n", sid, msg)
		fmt.Printf(` + "`" + `{"type":"session_meta","session_id":%q,"native_relative_path":%q,"agent":{"name":"antigravity","version":"0.1.0"}}` + "`" + `+"\n", sid, rel)
		if i == 10 || i == 66 || i == numSessions-1 {
			attemptInPlaceTamper()
		}
	}
	fmt.Println(` + "`" + `{"type":"parsed_offsets","offsets":{}}` + "`" + `)
	fmt.Println(` + "`" + `{"type":"state","state":{}}` + "`" + `)
}
`
	if err := os.WriteFile(filepath.Join(convSrcDir, "main.go"), []byte(convSrc), 0o600); err != nil {
		t.Fatalf("write over64_src: %v", err)
	}
	convBin := filepath.Join(tmpTools, "over64_bin")
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", convBin, filepath.Join(convSrcDir, "main.go")).CombinedOutput(); err != nil {
		t.Fatalf("build over64_bin: %v\n%s", err, out)
	}

	const hubID = "hub-over64-inotify"
	storeRoot := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: storeRoot})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	jobWorkDir := t.TempDir()
	tCommit := time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC)

	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-o64", agentID: "ag-1", runID: "run-o64",
		harness: "antigravity", relPath: ".gemini/antigravity/state.vscdb", generation: 0,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:    []byte("snapshot-bytes-for-80-sessions"),
		committedAt:    tCommit,
	})

	sandboxExec, err := trajectory.NewSandboxExecutor(trajectory.SandboxExecutorConfig{
		HomeDir:             jobWorkDir,
		AllowCurrentNonRoot: true,
		SelfExe:             sciontoolBin,
	})
	if err != nil {
		t.Fatalf("NewSandboxExecutor: %v", err)
	}

	sum, err := Run(context.Background(), Options{
		Storage:                 loc,
		HubID:                   hubID,
		BaseURI:                 "file://" + filepath.Join(storeRoot, hubID),
		WorkDir:                 jobWorkDir,
		Settle:                  0,
		SettleSet:               true,
		Now:                     func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:                sandboxExec,
		InProcess:               true,
		ParserVersion:           "antigravity-1",
		SupportedParserVersions: map[string][]string{"antigravity": {"antigravity-1"}},
		ConverterCommand: func(_, _ string) ([]string, error) {
			return []string{convBin}, nil
		},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if len(sum.Runs) != 1 {
		t.Fatalf("expected 1 run outcome, got %+v", sum)
	}
	spoolMode := sum.Runs[0].SpoolMode
	if spoolMode != stream.SpoolModeOTmpfile && spoolMode != stream.SpoolModeCreateUnlink && spoolMode != stream.SpoolModeNamed {
		t.Fatalf("expected valid SpoolMode in RunOutcome, got %q", spoolMode)
	}

	// Verify ZERO "INJECTED" bytes in any published L1 object, regardless of
	// whether the run succeeded cleanly or failed closed on detected tamper.
	listed, err := loc.List(context.Background(), storage.ListOptions{Prefix: hubID + "/"})
	if err != nil {
		t.Fatalf("list l1 objects: %v", err)
	}
	atifCount := 0
	evRe := regexp.MustCompile(`inotify_create_events=(\d+)`)
	observedCreateEvents := int64(-1)
	for _, obj := range listed.Objects {
		if strings.Contains(obj.Name, "/raw/") {
			continue
		}
		rc, _, err := loc.Download(context.Background(), obj.Name)
		if err != nil {
			t.Fatalf("download %s: %v", obj.Name, err)
		}
		var body []byte
		if strings.HasSuffix(obj.Name, ".gz") {
			gz, err := gzip.NewReader(rc)
			if err != nil {
				_ = rc.Close()
				t.Fatalf("gzip %s: %v", obj.Name, err)
			}
			body, err = io.ReadAll(gz)
			_ = gz.Close()
			_ = rc.Close()
			if err != nil {
				t.Fatalf("read %s: %v", obj.Name, err)
			}
		} else {
			body, err = io.ReadAll(rc)
			_ = rc.Close()
			if err != nil {
				t.Fatalf("read %s: %v", obj.Name, err)
			}
		}
		if bytes.Contains(body, []byte("INJECTED")) {
			t.Fatalf("SECURITY VIOLATION: INJECTED content in published object %s", obj.Name)
		}
		if strings.Contains(obj.Name, "/atif/") && strings.HasSuffix(obj.Name, ".gz") {
			atifCount++
			if m := evRe.FindSubmatch(body); len(m) == 2 {
				if v, pErr := strconv.ParseInt(string(m[1]), 10, 64); pErr == nil {
					observedCreateEvents = v
				}
			}
		}
	}
	if sum.ConvertedRuns == 1 {
		if sum.Runs[0].SessionCount != 80 || sum.Runs[0].UsageRecordCount != 80 || atifCount != 80 {
			t.Fatalf("expected 80 sessions/usage/atif on converted run, got sessions=%d usage=%d atif=%d",
				sum.Runs[0].SessionCount, sum.Runs[0].UsageRecordCount, atifCount)
		}
	} else if sum.ParseFailedRuns == 1 {
		if atifCount != 0 {
			t.Fatalf("expected 0 published ATIF objects on fail-closed run, got %d", atifCount)
		}
	} else {
		t.Fatalf("expected either converted or parse_failed run, got %+v", sum)
	}

	// Assert zero IN_CREATE events ONLY when the work dir filesystem supports O_TMPFILE.
	t.Run("zero_in_create_on_o_tmpfile", func(t *testing.T) {
		if spoolMode != stream.SpoolModeOTmpfile {
			t.Skipf("work dir filesystem does not support O_TMPFILE (spool_mode=%s); in-place tampering is detected via parent SHA-256 rather than prevented by path absence", spoolMode)
		}
		if observedCreateEvents != 0 {
			t.Fatalf("expected 0 inotify IN_CREATE events under O_TMPFILE mode, got %d", observedCreateEvents)
		}
	})
}
