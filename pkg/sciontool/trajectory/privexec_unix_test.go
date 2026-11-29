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
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"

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
		for i := 3; i < len(os.Args)-1; i++ {
			switch os.Args[i] {
			case "--src":
				src = os.Args[i+1]
				i++
			case "--dst":
				dst = os.Args[i+1]
				i++
			}
		}
		if err := shipper.VacuumSQLiteSnapshotInCurrentProcess(context.Background(), src, dst); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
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
  echo $! > "$pidfile"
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

	// 2. Output exceeding cap returns ErrExportOutputCapExceeded.
	out2 := filepath.Join(t.TempDir(), "exp2.out")
	err = runner(context.Background(), []string{fakeExporter, "--big", "--out={out}"}, out2, 4096)
	assert.ErrorIs(t, err, shipper.ErrExportOutputCapExceeded)

	// 3. Context timeout kills the entire process group including grandchildren.
	out3 := filepath.Join(t.TempDir(), "exp3.out")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	err = runner(ctx, []string{fakeExporter, "--sleep", "--pidfile=" + pidFile, "--out={out}"}, out3, 4096)
	assert.ErrorIs(t, err, context.DeadlineExceeded)

	pidBytes, rerr := os.ReadFile(pidFile)
	require.NoError(t, rerr, "grandchild should have recorded its PID before timeout")
	grandchildPID, perr := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	require.NoError(t, perr)
	require.Greater(t, grandchildPID, 0)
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

	// 1. Fail closed when ownerUID <= 0.
	prodZero := newSnapshotProducer(home, 0, 0)
	require.NotNil(t, prodZero)
	assert.ErrorIs(t, prodZero(context.Background(), "/tmp/a.db", "/tmp/b.db"), shipper.ErrRootSQLiteRefused)

	expZero := newExportRunner(home, 0, 0)
	assert.ErrorIs(t, expZero(context.Background(), []string{"/bin/true", "{out}"}, "/tmp/b.out", 1024), shipper.ErrRootExportRefused)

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

	// 3. Positive root-to-agent-UID SQLite VACUUM INTO drop end-to-end through shipper:
	//    - child runs as UID 65534 without SUPER_SECRET_TOKEN (checked in TestMain)
	//    - root opens produced temp file via pinned openTmpFileNoFollow (owner + nlink==1)
	//    - concatenated decompressed segments match artifact_size and artifact_sha256
	convRel := ".gemini/antigravity-cli/conversations/conv-root.db"
	dbPath := filepath.Join(home, filepath.FromSlash(convRel))
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TABLE events (id INTEGER PRIMARY KEY, body TEXT); INSERT INTO events(body) VALUES ('root-drop-verified');`)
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
}
