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

package trajectory

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/suppgroups"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/shipper"
)

// TestMain lets this test binary serve as /proc/self/exe for the dropped-UID
// "internal vacuum-sqlite" subprocess when TestNewSnapshotProducerAndExportRunner_RootCredentialDrop
// runs as real root, mirroring cmd/sciontool/commands/internal_vacuum_sqlite.go.
func TestMain(m *testing.M) {
	if len(os.Args) >= 3 && os.Args[1] == "internal" && os.Args[2] == "vacuum-sqlite" {
		if os.Geteuid() == 0 {
			_, _ = fmt.Fprintln(os.Stderr, shipper.ErrRootSQLiteRefused)
			os.Exit(1)
		}
		if os.Getenv("SUPER_SECRET_TOKEN") != "" {
			_, _ = fmt.Fprintln(os.Stderr, "secret env var leaked into dropped-privilege vacuum-sqlite child")
			os.Exit(1)
		}
		var src, dst string
		var maxBytes int64
		var allowTables []string
		for i := 3; i < len(os.Args)-1; i++ {
			switch os.Args[i] {
			case "--src":
				src = os.Args[i+1]
				i++
			case "--dst":
				dst = os.Args[i+1]
				i++
			case "--max-bytes":
				maxBytes, _ = strconv.ParseInt(os.Args[i+1], 10, 64)
				i++
			case "--allow-tables":
				if os.Args[i+1] != "" {
					allowTables = append(allowTables, strings.Split(os.Args[i+1], ",")...)
				}
				i++
			}
		}
		var sigCh chan os.Signal
		if maxBytes > 0 {
			sigCh = make(chan os.Signal, 1)
			signal.Notify(sigCh, syscall.SIGXFSZ)
			lim := &unix.Rlimit{Cur: uint64(maxBytes), Max: uint64(maxBytes)}
			if err := unix.Setrlimit(unix.RLIMIT_FSIZE, lim); err != nil {
				_, _ = fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
		if strings.HasSuffix(src, "-sleep.db") {
			time.Sleep(5 * time.Second)
			os.Exit(0)
		}
		if strings.HasSuffix(src, "-flood-stderr.db") {
			chunk := bytes.Repeat([]byte("E"), 32*1024)
			for i := 0; i < 48; i++ { // 1.5 MiB > 64 KiB cap
				_, _ = os.Stderr.Write(chunk)
			}
			os.Exit(1)
		}
		if strings.HasSuffix(src, "-setsid-stderr.db") {
			gc := exec.Command("/bin/sleep", "20")
			gc.Stderr = os.Stderr
			gc.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			if serr := gc.Start(); serr != nil {
				_, _ = fmt.Fprintln(os.Stderr, serr)
				os.Exit(1)
			}
			_ = os.WriteFile(dst+".pid", []byte(strconv.Itoa(gc.Process.Pid)), 0o600)
			os.Exit(0)
		}
		vacCtx := context.Background()
		if len(allowTables) > 0 {
			vacCtx = shipper.WithSnapshotAllowedTables(vacCtx, allowTables)
		}
		if err := shipper.VacuumSQLiteSnapshotInCurrentProcess(vacCtx, src, dst); err != nil {
			hitFsize := false
			if sigCh != nil {
				select {
				case <-sigCh:
					hitFsize = true
				default:
				}
			}
			if hitFsize {
				_, _ = fmt.Fprintln(os.Stderr, shipper.ErrSnapshotCapExceeded.Error()+": "+err.Error())
			} else {
				_, _ = fmt.Fprintln(os.Stderr, err)
			}
			os.Exit(1)
		}
		os.Exit(0)
	}
	if len(os.Args) >= 3 && os.Args[1] == "internal" && os.Args[2] == "exec-export" {
		if os.Geteuid() == 0 {
			_, _ = fmt.Fprintln(os.Stderr, shipper.ErrRootExportRefused)
			os.Exit(1)
		}
		var maxBytes int64
		var target []string
		for i := 3; i < len(os.Args); i++ {
			if os.Args[i] == "--" {
				target = os.Args[i+1:]
				break
			}
			if os.Args[i] == "--max-bytes" && i+1 < len(os.Args) {
				maxBytes, _ = strconv.ParseInt(os.Args[i+1], 10, 64)
				i++
			}
		}
		if len(target) == 0 {
			_, _ = fmt.Fprintln(os.Stderr, "exec-export missing target command")
			os.Exit(1)
		}
		if maxBytes > 0 {
			capBytes := uint64(maxBytes) + 1
			lim := &unix.Rlimit{Cur: capBytes, Max: capBytes}
			if err := unix.Setrlimit(unix.RLIMIT_FSIZE, lim); err != nil {
				_, _ = fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
		if err := syscall.Exec(target[0], target, os.Environ()); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

func TestNewExportRunner_FakeCommandNoSecretsCapAndTimeout(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("non-root test; root privilege drop is covered by TestNewSnapshotProducerAndExportRunner_RootCredentialDrop")
	}
	home := t.TempDir()
	binDir := t.TempDir()
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	fakeExporter := filepath.Join(binDir, "fake-export")
	script := `#!/bin/sh
out=""
mode="normal"
pidfile=""
for arg in "$@"; do
  case "$arg" in
    --out=*) out="${arg#--out=}" ;;
    --big) mode="big" ;;
    --sleep) mode="sleep" ;;
    --pidfile=*) pidfile="${arg#--pidfile=}" ;;
  esac
done
if [ -n "$SUPER_SECRET_TOKEN" ]; then
  echo "SECRET LEAKED" > "$out"
  exit 1
fi
if [ "$mode" = "sleep" ]; then
  sleep 30 &
  printf '%s\n' "$!" > "$pidfile.tmp"
  mv "$pidfile.tmp" "$pidfile"
  wait
  exit 0
fi
if [ "$mode" = "big" ]; then
  dd if=/dev/zero bs=1024 count=20 of="$out" 2>/dev/null
  exit 0
fi
printf '{"exported":true}\n' > "$out"
`
	require.NoError(t, os.WriteFile(fakeExporter, []byte(script), 0o755))
	t.Setenv("SUPER_SECRET_TOKEN", "must-not-leak")

	runner := newExportRunner(home, os.Getuid(), os.Getgid())

	// 1. Normal execution: no secrets leaked, output written.
	out1 := filepath.Join(t.TempDir(), "exp1.out")
	err := runner(context.Background(), []string{fakeExporter, "--out={out}"}, out1, 4096)
	require.NoError(t, err)
	got, err := os.ReadFile(out1)
	require.NoError(t, err)
	assert.Equal(t, "{\"exported\":true}\n", string(got))

	// 2. Output exceeding cap returns ErrSnapshotCapExceeded (enforced via RLIMIT_FSIZE + monitor).
	out2 := filepath.Join(t.TempDir(), "exp2.out")
	err = runner(context.Background(), []string{fakeExporter, "--big", "--out={out}"}, out2, 4096)
	assert.ErrorIs(t, err, shipper.ErrSnapshotCapExceeded)
	if fi, serr := os.Stat(out2); serr == nil {
		assert.LessOrEqual(t, fi.Size(), int64(4097), "RLIMIT_FSIZE must cap on-disk file size")
	}

	// 3. O4: relative ./ command and ambient-PATH-only bare command are refused.
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	_, rerrRel := resolveExportExecutable("./fake-export")
	assert.Error(t, rerrRel)
	_, rerrAmbient := resolveExportExecutable("fake-export")
	assert.Error(t, rerrAmbient, "bare command in ambient PATH outside rootexec.SearchPath must not resolve")

	// 4. O2: background grandchild left behind by a normally-exiting exporter is killed.
	bgPidFile := filepath.Join(t.TempDir(), "bg-grandchild.pid")
	bgScript := filepath.Join(binDir, "bg-export")
	require.NoError(t, os.WriteFile(bgScript, []byte("#!/bin/sh\nsleep 30 &\necho $! > \"$1\"\nprintf 'ok' > \"$2\"\nexit 0\n"), 0o755))
	outBG := filepath.Join(t.TempDir(), "exp-bg.out")
	require.NoError(t, runner(context.Background(), []string{bgScript, bgPidFile, "{out}"}, outBG, 4096))
	bgPIDBytes, err := os.ReadFile(bgPidFile)
	require.NoError(t, err)
	bgPID, err := strconv.Atoi(strings.TrimSpace(string(bgPIDBytes)))
	require.NoError(t, err)
	bgDeadline := time.Now().Add(2 * time.Second)
	for syscall.Kill(bgPID, 0) != syscall.ESRCH {
		if time.Now().After(bgDeadline) {
			_ = syscall.Kill(bgPID, syscall.SIGKILL)
			t.Fatalf("background grandchild PID %d survived normal exporter exit", bgPID)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// 5. Context timeout kills the entire process group including grandchildren.
	// Synchronize on atomic PID file publication before expiring the context so
	// slow process startup under CI/race load cannot race the deadline.
	out3 := filepath.Join(t.TempDir(), "exp3.out")
	safetyCtx, safetyCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer safetyCancel()
	timeoutCtx, expireTimeout, cleanupTimeout := newTriggerDeadlineContext(safetyCtx)
	defer cleanupTimeout()

	errCh := make(chan error, 1)
	go func() {
		errCh <- runner(timeoutCtx, []string{fakeExporter, "--sleep", "--pidfile=" + pidFile, "--out={out}"}, out3, 4096)
	}()
	runnerJoined := false
	defer func() {
		if !runnerJoined {
			cleanupTimeout()
			if derr := <-errCh; derr != nil {
				t.Logf("cleanup wait for export runner returned: %v", derr)
			}
		}
	}()

	var pidBytes []byte
	pidWaitDeadline := time.Now().Add(5 * time.Second)
	for {
		var rerr error
		pidBytes, rerr = os.ReadFile(pidFile)
		if rerr == nil {
			break
		}
		require.True(t, os.IsNotExist(rerr), "unexpected error reading grandchild PID file: %v", rerr)
		select {
		case err = <-errCh:
			runnerJoined = true
			t.Fatalf("runner exited before grandchild PID file was written: %v", err)
		default:
		}
		if time.Now().After(pidWaitDeadline) {
			expireTimeout()
			err = <-errCh
			runnerJoined = true
			t.Fatalf("timed out waiting for grandchild PID file (runner err=%v)", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	grandchildPID, perr := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	require.NoError(t, perr, "grandchild PID file should contain a valid PID, got %q", string(pidBytes))
	require.Greater(t, grandchildPID, 0)

	expireTimeout()
	err = <-errCh
	runnerJoined = true
	assert.ErrorIs(t, err, context.DeadlineExceeded)

	// Poll briefly for kernel teardown of the SIGKILLed grandchild.
	deadline := time.Now().Add(2 * time.Second)
	for {
		kerr := syscall.Kill(grandchildPID, 0)
		if kerr == syscall.ESRCH {
			break
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(grandchildPID, syscall.SIGKILL)
			t.Fatalf("grandchild PID %d survived process-group kill (kill 0 err=%v)", grandchildPID, kerr)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// 6. R1 regression: a grandchild that escapes the process group via setsid
	//    and holds fd 2 (stderr) open must NOT block the runner past its drain
	//    bound or parent context deadline.
	if setsidPath, serr := exec.LookPath("setsid"); serr == nil {
		setsidScript := filepath.Join(binDir, "setsid-hold-stderr")
		setsidPidFile := filepath.Join(t.TempDir(), "setsid.pid")
		require.NoError(t, os.WriteFile(setsidScript, []byte(fmt.Sprintf(
			"#!/bin/sh\n%s sleep 20 >/dev/null </dev/null &\necho $! > \"$1\"\nsleep 0.1\nprintf 'ok' > \"$2\"\nexit 0\n",
			setsidPath,
		)), 0o755))
		t.Cleanup(func() {
			if raw, rerr := os.ReadFile(setsidPidFile); rerr == nil {
				if p, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && p > 0 {
					_ = syscall.Kill(p, syscall.SIGKILL)
				}
			}
		})
		outSetsid := filepath.Join(t.TempDir(), "exp-setsid.out")
		shortCtx, shortCancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
		defer shortCancel()
		start := time.Now()
		require.NoError(t, runner(shortCtx, []string{setsidScript, setsidPidFile, "{out}"}, outSetsid, 4096))
		elapsed := time.Since(start)
		assert.Less(t, elapsed, 3*time.Second, "setsid grandchild holding fd 2 must not block runner (took %s)", elapsed)
	}
}

type triggerDeadlineContext struct {
	context.Context
	done chan struct{}
	once sync.Once
	mu   sync.RWMutex
	err  error
}

// newTriggerDeadlineContext wraps parent so a test can deterministically expire
// the context with context.DeadlineExceeded after an external readiness signal
// while still honoring parent's safety deadline.
func newTriggerDeadlineContext(parent context.Context) (*triggerDeadlineContext, func(), func()) {
	c := &triggerDeadlineContext{
		Context: parent,
		done:    make(chan struct{}),
	}
	stop := context.AfterFunc(parent, func() {
		c.finish(parent.Err())
	})
	expire := func() {
		c.finish(context.DeadlineExceeded)
	}
	cleanup := func() {
		stop()
		c.finish(context.Canceled)
	}
	return c, expire, cleanup
}

func (c *triggerDeadlineContext) finish(err error) {
	c.once.Do(func() {
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
		close(c.done)
	})
}

func (c *triggerDeadlineContext) Done() <-chan struct{} {
	return c.done
}

func (c *triggerDeadlineContext) Err() error {
	c.mu.RLock()
	err := c.err
	c.mu.RUnlock()
	if err != nil {
		return err
	}
	return c.Context.Err()
}

type rootDropUploader struct {
	segments []shipper.Segment
}

func (u *rootDropUploader) Ship(_ context.Context, seg shipper.Segment) (shipper.ShipResult, error) {
	u.segments = append(u.segments, seg)
	return shipper.ShipResult{Outcome: shipper.OutcomeCommitted, SegmentID: "seg-root-ok"}, nil
}

func TestNewSnapshotProducerAndExportRunner_RootCredentialDrop(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root (euid == 0) to exercise SysProcAttr.Credential privilege drop")
	}

	const nobodyUID, nobodyGID = 65534, 65534

	// Create a 0755 parent outside t.TempDir() (which uses 0700) so UID 65534
	// can traverse into both home and binDir.
	rootTmp, err := os.MkdirTemp("", "scion-root-drop-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(rootTmp) })
	require.NoError(t, os.Chmod(rootTmp, 0o755))

	home := filepath.Join(rootTmp, "home")
	require.NoError(t, os.MkdirAll(home, 0o755))
	require.NoError(t, os.Chown(home, nobodyUID, nobodyGID))

	t.Setenv("SUPER_SECRET_TOKEN", "must-not-leak")

	// 1. Fail closed when ownerUID or ownerGID is not positive.
	for _, pair := range [][2]int{{0, 0}, {nobodyUID, 0}, {nobodyUID, -1}, {0, nobodyGID}, {-1, nobodyGID}, {-1, -1}} {
		prod := newSnapshotProducer(home, pair[0], pair[1])
		require.NotNil(t, prod)
		assert.ErrorIs(t, prod(context.Background(), "/tmp/a.db", "/tmp/b.db"), shipper.ErrRootSQLiteRefused,
			"newSnapshotProducer(%d, %d) must fail closed", pair[0], pair[1])

		exp := newExportRunner(home, pair[0], pair[1])
		assert.ErrorIs(t, exp(context.Background(), []string{"/bin/true", "{out}"}, "/tmp/b.out", 1024), shipper.ErrRootExportRefused,
			"newExportRunner(%d, %d) must fail closed", pair[0], pair[1])
	}

	// 2. Export runner drops to nobodyUID:nobodyGID with no secret env vars.
	binDir := filepath.Join(rootTmp, "bin")
	require.NoError(t, os.MkdirAll(binDir, 0o755))
	require.NoError(t, os.Chmod(binDir, 0o755))
	scriptPath := filepath.Join(binDir, "print-uid")
	require.NoError(t, os.WriteFile(scriptPath, []byte("#!/bin/sh\nif [ -n \"$SUPER_SECRET_TOKEN\" ]; then exit 2; fi\nid -u > \"$1\"\n"), 0o755))
	outPath := filepath.Join(home, "uid.out")
	expDropped := newExportRunner(home, nobodyUID, nobodyGID)
	require.NoError(t, expDropped(context.Background(), []string{scriptPath, "{out}"}, outPath, 1024))
	uidBytes, err := os.ReadFile(outPath)
	require.NoError(t, err)
	assert.Equal(t, strconv.Itoa(nobodyUID), strings.TrimSpace(string(uidBytes)))

	// 2b. Dropped-UID export enforces RLIMIT_FSIZE even without CAP_SYS_RESOURCE.
	bigScriptPath := filepath.Join(binDir, "write-big")
	require.NoError(t, os.WriteFile(bigScriptPath, []byte("#!/bin/sh\ndd if=/dev/zero of=\"$1\" bs=1024 count=20 2>/dev/null\nexit 0\n"), 0o755))
	outBigRoot := filepath.Join(home, "big.out")
	err = expDropped(context.Background(), []string{bigScriptPath, "{out}"}, outBigRoot, 4096)
	assert.ErrorIs(t, err, shipper.ErrSnapshotCapExceeded)
	if fi, serr := os.Stat(outBigRoot); serr == nil {
		assert.LessOrEqual(t, fi.Size(), int64(4097), "RLIMIT_FSIZE must cap dropped-UID export file size")
	}

	// 3. Positive root-to-agent-UID SQLite VACUUM INTO drop end-to-end through shipper:
	//    - child runs as UID 65534 without SUPER_SECRET_TOKEN (checked in TestMain)
	//    - root opens produced temp file via pinned openTmpFileNoFollow (owner + nlink==1)
	//    - concatenated decompressed segments match artifact_size and artifact_sha256
	convRel := ".gemini/antigravity-cli/conversations/11111111-2222-4333-8444-555555555555.db"
	dbPath := filepath.Join(home, filepath.FromSlash(convRel))
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	_, err = db.Exec(`
		CREATE TABLE battle_mode_infos (idx INTEGER PRIMARY KEY, data BLOB);
		CREATE TABLE executor_metadata (idx INTEGER PRIMARY KEY, data BLOB);
		CREATE TABLE gen_metadata (idx INTEGER PRIMARY KEY, data BLOB, size INTEGER NOT NULL DEFAULT 0);
		CREATE TABLE parent_references (idx INTEGER PRIMARY KEY, data BLOB);
		CREATE TABLE steps (
			idx INTEGER PRIMARY KEY,
			step_type INTEGER NOT NULL DEFAULT 0,
			status INTEGER NOT NULL DEFAULT 0,
			has_subtrajectory NUMERIC NOT NULL DEFAULT false,
			metadata BLOB,
			error_details BLOB,
			permissions BLOB,
			task_details BLOB,
			render_info BLOB,
			step_payload BLOB,
			step_format INTEGER NOT NULL DEFAULT 0
		);
		CREATE TABLE trajectory_meta (trajectory_id TEXT PRIMARY KEY, cascade_id TEXT, trajectory_type INTEGER, source INTEGER);
		CREATE TABLE trajectory_metadata_blob (id TEXT PRIMARY KEY DEFAULT "main", data BLOB);
		INSERT INTO trajectory_meta(trajectory_id, cascade_id, trajectory_type, source) VALUES ('root-drop-verified', 'c1', 1, 1);
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	// Chown all created dirs and the DB file to nobodyUID:nobodyGID.
	for _, p := range []string{
		filepath.Join(home, ".gemini"),
		filepath.Join(home, ".gemini/antigravity-cli"),
		filepath.Join(home, ".gemini/antigravity-cli/conversations"),
		dbPath,
	} {
		require.NoError(t, os.Chown(p, nobodyUID, nobodyGID))
	}

	up := &rootDropUploader{}
	s, err := shipper.New(shipper.Config{
		HomeDir:          home,
		RunID:            "run-root-drop",
		Harness:          "antigravity",
		BackfillExisting: true,
		MaxSegmentBytes:  4096,
		Uploader:         up,
		SnapshotProducer: newSnapshotProducer(home, nobodyUID, nobodyGID),
	})
	require.NoError(t, err)

	res, err := s.RunRound(context.Background(), shipper.RoundOptions{Reason: shipper.ReasonPeriodic})
	require.NoError(t, err)
	require.Empty(t, res.ArtifactErrors)
	require.GreaterOrEqual(t, res.SegmentsShipped, 1)

	var combined bytes.Buffer
	var wantSize int64
	var wantSHA string
	for _, seg := range up.segments {
		assert.Equal(t, shipper.ArtifactKindSnapshot, seg.ArtifactKind)
		assert.Equal(t, shipper.SnapshotMethodVacuumInto, seg.SnapshotMethod)
		require.NotNil(t, seg.ArtifactSize)
		wantSize = *seg.ArtifactSize
		wantSHA = seg.ArtifactSHA256
		gz, gerr := gzip.NewReader(bytes.NewReader(seg.Compressed))
		require.NoError(t, gerr)
		raw, rerr := io.ReadAll(gz)
		require.NoError(t, gz.Close())
		require.NoError(t, rerr)
		combined.Write(raw)
	}
	require.Equal(t, wantSize, int64(combined.Len()))
	sum := sha256.Sum256(combined.Bytes())
	assert.Equal(t, wantSHA, hex.EncodeToString(sum[:]))

	// Verify tmp/ is 0700, owned by nobodyUID, and clean after commit.
	tmpFI, err := os.Stat(shipper.TmpDir(home))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), tmpFI.Mode().Perm())
	st, ok := tmpFI.Sys().(*syscall.Stat_t)
	require.True(t, ok)
	assert.Equal(t, uint32(nobodyUID), st.Uid)
	entries, err := os.ReadDir(shipper.TmpDir(home))
	require.NoError(t, err)
	assert.Empty(t, entries)

	// 4. Hard RLIMIT_FSIZE bound in dropped vacuum child: calling newSnapshotProducer
	//    directly with a 4096-byte cap on a larger DB fails with ErrSnapshotCapExceeded
	//    and never writes > 4096 bytes to disk.
	bigDBPath := filepath.Join(home, ".gemini/antigravity-cli/conversations/conv-rlimit.db")
	bigDB, err := sql.Open("sqlite", bigDBPath)
	require.NoError(t, err)
	_, err = bigDB.Exec(`CREATE TABLE blobs (id INTEGER PRIMARY KEY, body TEXT);`)
	require.NoError(t, err)
	for i := 0; i < 200; i++ {
		_, err = bigDB.Exec(`INSERT INTO blobs(body) VALUES (?);`, strings.Repeat("rlimit-test-payload-", 20))
		require.NoError(t, err)
	}
	require.NoError(t, bigDB.Close())
	require.NoError(t, os.Chown(bigDBPath, nobodyUID, nobodyGID))

	rlimitDst := filepath.Join(shipper.TmpDir(home), "rlimit-out.db")
	prod := newSnapshotProducer(home, nobodyUID, nobodyGID)
	err = prod(shipper.WithSnapshotMaxBytes(context.Background(), 4096), bigDBPath, rlimitDst)
	assert.ErrorIs(t, err, shipper.ErrSnapshotCapExceeded)
	if fi, serr := os.Stat(rlimitDst); serr == nil {
		assert.LessOrEqual(t, fi.Size(), int64(4096), "RLIMIT_FSIZE must prevent temp file from exceeding cap")
		_ = os.Remove(rlimitDst)
	}

	// 5. N1 regression: dropped vacuum child killed by round deadline returns
	//    wrapped context.DeadlineExceeded so shipper does not count it as an artifact failure.
	dlCtx, dlCancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer dlCancel()
	err = prod(dlCtx, filepath.Join(home, "conv-sleep.db"), filepath.Join(shipper.TmpDir(home), "sleep-out.db"))
	assert.ErrorIs(t, err, context.DeadlineExceeded)

	// 6. O3 regression: vacuum child flooding > 1 MiB to stderr has its captured
	//    stderr bounded to maxChildStderrBytes (64 KiB).
	err = prod(context.Background(), filepath.Join(home, "conv-flood-stderr.db"), filepath.Join(shipper.TmpDir(home), "flood-out.db"))
	require.Error(t, err)
	assert.LessOrEqual(t, len(err.Error()), maxChildStderrBytes+256, "captured stderr must be capped at 64 KiB")

	// 7. O3 regression: vacuum step enforces its own vacuumTimeout even when
	//    the parent round context has no shorter deadline.
	origTimeout := vacuumTimeout
	vacuumTimeout = 150 * time.Millisecond
	t.Cleanup(func() { vacuumTimeout = origTimeout })
	err = prod(context.Background(), filepath.Join(home, "conv-sleep.db"), filepath.Join(shipper.TmpDir(home), "step-timeout-out.db"))
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	vacuumTimeout = origTimeout

	// 8. L1 regression: a vacuum child that leaves behind a setsid grandchild
	//    holding fd 2 (stderr) open must not hang root's Wait past WaitDelay.
	origWaitDelay := vacuumWaitDelay
	vacuumWaitDelay = 500 * time.Millisecond
	t.Cleanup(func() { vacuumWaitDelay = origWaitDelay })
	setsidDst := filepath.Join(shipper.TmpDir(home), "setsid-out.db")
	t.Cleanup(func() {
		if raw, rerr := os.ReadFile(setsidDst + ".pid"); rerr == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && p > 0 {
				_ = syscall.Kill(p, syscall.SIGKILL)
			}
		}
		_ = os.Remove(setsidDst + ".pid")
	})
	setsidCtx, setsidCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer setsidCancel()
	start := time.Now()
	_ = prod(setsidCtx, filepath.Join(home, "conv-setsid-stderr.db"), setsidDst)
	elapsed := time.Since(start)
	assert.Less(t, elapsed, 3*time.Second, "vacuum producer must not block past WaitDelay on setsid grandchild holding fd 2 (took %s)", elapsed)

	// 9. Dropped-privilege allowlist-copy: copies only allowlisted tables,
	//    strips credential rows (0 raw canary bytes), and propagates
	//    ErrSnapshotNoAllowlistedTables when zero allowlisted tables exist.
	const privCanary = "CANARY_ROOT_DROP_CRED_998877"
	ocDBPath := filepath.Join(home, "opencode-drop.db")
	ocDB, err := sql.Open("sqlite", ocDBPath)
	require.NoError(t, err)
	_, err = ocDB.Exec(`
		CREATE TABLE session_v2 (id TEXT PRIMARY KEY, title TEXT);
		CREATE TABLE credential (provider TEXT PRIMARY KEY, token TEXT);
		INSERT INTO session_v2 VALUES ('s1', 'dropped-ok');
		INSERT INTO credential VALUES ('anthropic', '` + privCanary + `');
	`)
	require.NoError(t, err)
	require.NoError(t, ocDB.Close())
	require.NoError(t, os.Chown(ocDBPath, nobodyUID, nobodyGID))

	allowDst := filepath.Join(shipper.TmpDir(home), "allowlist-out.db")
	allowCtx := shipper.WithSnapshotAllowedTables(context.Background(), []string{"project", "session_v2", "session_message", "session_part"})
	require.NoError(t, prod(allowCtx, ocDBPath, allowDst))
	allowRaw, err := os.ReadFile(allowDst)
	require.NoError(t, err)
	assert.False(t, bytes.Contains(allowRaw, []byte(privCanary)), "credential canary leaked in dropped-privilege allowlist_copy")
	_ = os.Remove(allowDst)

	noMatchDBPath := filepath.Join(home, "opencode-nomatch.db")
	noMatchDB, err := sql.Open("sqlite", noMatchDBPath)
	require.NoError(t, err)
	_, err = noMatchDB.Exec(`CREATE TABLE credential (provider TEXT PRIMARY KEY, token TEXT); INSERT INTO credential VALUES ('anthropic', 'secret');`)
	require.NoError(t, err)
	require.NoError(t, noMatchDB.Close())
	require.NoError(t, os.Chown(noMatchDBPath, nobodyUID, nobodyGID))

	noMatchDst := filepath.Join(shipper.TmpDir(home), "nomatch-out.db")
	err = prod(allowCtx, noMatchDBPath, noMatchDst)
	assert.ErrorIs(t, err, shipper.ErrSnapshotNoAllowlistedTables)
}

// TestRealSciontoolBinary_InternalSubcommands_RootCredentialDrop pins Pass 5 O4:
// builds the real cmd/sciontool binary and exercises both hidden cobra
// subcommands ("internal vacuum-sqlite" and "internal exec-export") directly as
// root (refused) and dropped to UID 65534 (valid vacuum, RLIMIT_FSIZE -> SIGXFSZ,
// flag pass-through after "--", and relative executable path refusal).
func TestRealSciontoolBinary_InternalSubcommands_RootCredentialDrop(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root (euid == 0) to test real sciontool binary root refusal and credential drop")
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		if _, serr := os.Stat("/usr/local/go/bin/go"); serr == nil {
			goBin = "/usr/local/go/bin/go"
		} else {
			t.Skip("go toolchain not available in PATH")
		}
	}
	_, thisFile, _, ok := runtime.Caller(0)
	require.True(t, ok)
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "../../.."))

	const nobodyUID, nobodyGID = 65534, 65534
	rootTmp, err := os.MkdirTemp("", "scion-real-bin-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(rootTmp) })
	require.NoError(t, os.Chmod(rootTmp, 0o755))

	sciontoolBin := filepath.Join(rootTmp, "sciontool")
	buildCmd := exec.Command(goBin, "build", "-buildvcs=false", "-o", sciontoolBin, "./cmd/sciontool")
	buildCmd.Dir = repoRoot
	buildOut, err := buildCmd.CombinedOutput()
	require.NoError(t, err, "build sciontool failed: %s", string(buildOut))
	require.NoError(t, os.Chmod(sciontoolBin, 0o755))

	workDir := filepath.Join(rootTmp, "work")
	require.NoError(t, os.MkdirAll(workDir, 0o755))
	require.NoError(t, os.Chown(workDir, nobodyUID, nobodyGID))

	// Build a SQLite DB with enough rows to exceed 4096 bytes.
	dbPath := filepath.Join(workDir, "src.db")
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TABLE t (v TEXT);`)
	require.NoError(t, err)
	for i := 0; i < 150; i++ {
		_, err = db.Exec(`INSERT INTO t VALUES (?);`, strings.Repeat("real-bin-payload-", 20))
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())
	require.NoError(t, os.Chown(dbPath, nobodyUID, nobodyGID))

	// 1. Both subcommands refuse root (euid == 0).
	out, err := exec.Command(sciontoolBin, "internal", "vacuum-sqlite", "--src", dbPath, "--dst", filepath.Join(workDir, "root-refused.db")).CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), shipper.ErrRootSQLiteRefused.Error())

	out, err = exec.Command(sciontoolBin, "internal", "exec-export", "--", "/bin/true").CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), shipper.ErrRootExportRefused.Error())

	droppedCmd := func(args ...string) *exec.Cmd {
		c := exec.Command(sciontoolBin, args...)
		c.Dir = workDir
		c.SysProcAttr = &syscall.SysProcAttr{
			Credential: suppgroups.Credential(nobodyUID, nobodyGID),
		}
		return c
	}

	// 2. Dropped vacuum-sqlite succeeds and produces a nobody-owned valid DB.
	dstOK := filepath.Join(workDir, "ok.db")
	out, err = droppedCmd("internal", "vacuum-sqlite", "--src", dbPath, "--dst", dstOK).CombinedOutput()
	require.NoError(t, err, "vacuum-sqlite failed: %s", string(out))
	fi, err := os.Stat(dstOK)
	require.NoError(t, err)
	st, ok := fi.Sys().(*syscall.Stat_t)
	require.True(t, ok)
	assert.Equal(t, uint32(nobodyUID), st.Uid)

	// 3. Dropped vacuum-sqlite with --max-bytes 4096 hits RLIMIT_FSIZE (SIGXFSZ)
	//    and classifies as ErrSnapshotCapExceeded; a corrupt DB with --max-bytes
	//    must NOT be misclassified as ErrSnapshotCapExceeded.
	dstCap := filepath.Join(workDir, "cap.db")
	out, err = droppedCmd("internal", "vacuum-sqlite", "--src", dbPath, "--dst", dstCap, "--max-bytes", "4096").CombinedOutput()
	require.Error(t, err)
	assert.True(t, isSIGXFSZ(err) || strings.Contains(string(out), shipper.ErrSnapshotCapExceeded.Error()),
		"expected SIGXFSZ or ErrSnapshotCapExceeded from vacuum-sqlite --max-bytes, got err=%v out=%s", err, string(out))

	corruptPath := filepath.Join(workDir, "corrupt.db")
	require.NoError(t, os.WriteFile(corruptPath, []byte("not-a-valid-sqlite-database"), 0o600))
	require.NoError(t, os.Chown(corruptPath, nobodyUID, nobodyGID))
	out, err = droppedCmd("internal", "vacuum-sqlite", "--src", corruptPath, "--dst", filepath.Join(workDir, "corrupt-out.db"), "--max-bytes", "4096").CombinedOutput()
	require.Error(t, err)
	assert.NotContains(t, string(out), shipper.ErrSnapshotCapExceeded.Error(),
		"non-RLIMIT SQLite error must not be misclassified as ErrSnapshotCapExceeded")

	// 4. Dropped exec-export enforces RLIMIT_FSIZE -> SIGXFSZ.
	bigScript := filepath.Join(rootTmp, "write-big.sh")
	require.NoError(t, os.WriteFile(bigScript, []byte("#!/bin/sh\ndd if=/dev/zero of=\"$1\" bs=1024 count=20 2>/dev/null\n"), 0o755))
	expCapOut := filepath.Join(workDir, "exp-cap.out")
	err = droppedCmd("internal", "exec-export", "--max-bytes", "4096", "--", bigScript, expCapOut).Run()
	require.Error(t, err)
	if fi, serr := os.Stat(expCapOut); serr == nil {
		assert.LessOrEqual(t, fi.Size(), int64(4097))
	}

	// 5. Dropped exec-export passes flag-like arguments after "--" verbatim and refuses relative exe paths.
	out, err = droppedCmd("internal", "exec-export", "--", "/bin/echo", "--help", "--max-bytes", "5").CombinedOutput()
	require.NoError(t, err, "exec-export echo failed: %s", string(out))
	assert.Equal(t, "--help --max-bytes 5", strings.TrimSpace(string(out)))

	out, err = droppedCmd("internal", "exec-export", "--", "./relative-exe").CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "absolute executable path")

	// 6. Dropped vacuum-sqlite with --allow-tables filters excluded tables,
	//    enforces RLIMIT_FSIZE, and returns ErrSnapshotNoAllowlistedTables on zero match.
	const realBinCanary = "CANARY_REAL_BIN_CRED_554433"
	ocRealDBPath := filepath.Join(workDir, "opencode-real.db")
	ocRealDB, err := sql.Open("sqlite", ocRealDBPath)
	require.NoError(t, err)
	_, err = ocRealDB.Exec(`
		CREATE TABLE session_v2 (id TEXT PRIMARY KEY, body TEXT);
		CREATE TABLE credential (provider TEXT PRIMARY KEY, token TEXT);
		INSERT INTO credential VALUES ('anthropic', '` + realBinCanary + `');
	`)
	require.NoError(t, err)
	for i := 0; i < 150; i++ {
		_, err = ocRealDB.Exec(`INSERT INTO session_v2 VALUES (?, ?);`, fmt.Sprintf("s-%d", i), strings.Repeat("allowlist-payload-", 20))
		require.NoError(t, err)
	}
	require.NoError(t, ocRealDB.Close())
	require.NoError(t, os.Chown(ocRealDBPath, nobodyUID, nobodyGID))

	dstAllow := filepath.Join(workDir, "allow-ok.db")
	out, err = droppedCmd("internal", "vacuum-sqlite", "--src", ocRealDBPath, "--dst", dstAllow, "--allow-tables", "project,session_v2,session_message,session_part").CombinedOutput()
	require.NoError(t, err, "vacuum-sqlite --allow-tables failed: %s", string(out))
	allowBytes, err := os.ReadFile(dstAllow)
	require.NoError(t, err)
	assert.False(t, bytes.Contains(allowBytes, []byte(realBinCanary)), "credential canary leaked in real binary --allow-tables output")

	dstAllowCap := filepath.Join(workDir, "allow-cap.db")
	out, err = droppedCmd("internal", "vacuum-sqlite", "--src", ocRealDBPath, "--dst", dstAllowCap, "--allow-tables", "session_v2", "--max-bytes", "4096").CombinedOutput()
	require.Error(t, err)
	assert.True(t, isSIGXFSZ(err) || strings.Contains(string(out), shipper.ErrSnapshotCapExceeded.Error()),
		"expected SIGXFSZ or ErrSnapshotCapExceeded from vacuum-sqlite --allow-tables --max-bytes, got err=%v out=%s", err, string(out))

	out, err = droppedCmd("internal", "vacuum-sqlite", "--src", ocRealDBPath, "--dst", filepath.Join(workDir, "allow-nomatch.db"), "--allow-tables", "project").CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), shipper.ErrSnapshotNoAllowlistedTables.Error())
}

func TestCappedBuffer_BoundsMemory(t *testing.T) {
	cb := &childStderrBuffer{limit: maxChildStderrBytes}
	chunk := bytes.Repeat([]byte("X"), 64*1024)
	for i := 0; i < 32; i++ { // 2 MiB total
		n, err := cb.Write(chunk)
		require.NoError(t, err)
		assert.Equal(t, len(chunk), n)
	}
	assert.Equal(t, maxChildStderrBytes, len(cb.String()))
}

func TestPrivexec_OwnerChecksFailClosedOnNonPositiveUIDOrGID(t *testing.T) {
	origGeteuid := privexecGeteuid
	privexecGeteuid = func() int { return 0 }
	t.Cleanup(func() { privexecGeteuid = origGeteuid })

	home := t.TempDir()

	tests := []struct {
		name     string
		uid, gid int
	}{
		{name: "both zero", uid: 0, gid: 0},
		{name: "uid positive gid zero", uid: 1000, gid: 0},
		{name: "uid positive gid negative", uid: 1000, gid: -1},
		{name: "uid zero gid positive", uid: 0, gid: 1000},
		{name: "uid negative gid positive", uid: -1, gid: 1000},
		{name: "both negative", uid: -1, gid: -1},
		{name: "uid negative gid zero", uid: -1, gid: 0},
		{name: "uid zero gid negative", uid: 0, gid: -1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prod := newSnapshotProducer(home, tt.uid, tt.gid)
			require.NotNil(t, prod)
			assert.ErrorIs(t, prod(context.Background(), "/nonexistent/src.db", "/nonexistent/dst.db"), shipper.ErrRootSQLiteRefused)

			exp := newExportRunner(home, tt.uid, tt.gid)
			assert.ErrorIs(t, exp(context.Background(), []string{"/bin/true", "{out}"}, "/nonexistent/out", 1024), shipper.ErrRootExportRefused)
		})
	}
}
