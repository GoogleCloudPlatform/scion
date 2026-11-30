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

package antigravity

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	_ "modernc.org/sqlite" // Pure-Go SQLite driver ("sqlite")
)

const (
	// SnapshotMethodVacuumInto is the manifest snapshot_method for an
	// in-container SQLite VACUUM INTO snapshot (a single SQLite file).
	SnapshotMethodVacuumInto = telemetrycontract.TrajectorySnapshotMethodVacuumInto

	// SnapshotMethodRawCopyTar is the manifest snapshot_method for a broker
	// raw-copy harvest tar containing members "db" and optional "wal".
	SnapshotMethodRawCopyTar = telemetrycontract.TrajectorySnapshotMethodRawCopyTar

	// defaultMaxSnapshotBytes caps the unpacked size of a single snapshot DB
	// (or raw_copy_tar archive + extracted members) so hostile inputs cannot
	// exhaust local disk in the converter sandbox.
	defaultMaxSnapshotBytes int64 = 512 << 20 // 512 MiB

	integrityBusyTimeoutMs = 2000
)

var sqliteMagic = []byte("SQLite format 3\x00")

// materializedSnapshot holds a snapshot DB unpacked into a private temporary
// directory owned by the converter, ready for integrity checking and decoding.
type materializedSnapshot struct {
	DBPath  string
	HasWAL  bool
	Method  string
	cleanup func()
}

func (m *materializedSnapshot) Close() {
	if m != nil && m.cleanup != nil {
		m.cleanup()
		m.cleanup = nil
	}
}

// materializeSnapshot reads a snapshot stream from r and prepares a local
// SQLite DB file inside a private 0700 subdirectory of workDir.
//
// workDir MUST be non-empty (supplied via convert.Input.WorkDir); if empty,
// materializeSnapshot returns an error without writing anywhere on disk.
//
// Dispatch rules (P6 §S4 / p7-followups #21):
//   - method == "vacuum_into": single SQLite 3 file.
//   - method == "raw_copy_tar": deterministic uncompressed POSIX tar with
//     members "db" and optional "wal" ONLY (no other members, no path
//     traversal, no links/directories, bounded size).
//   - method == "raw_copy": explicitly rejected (unsupported legacy constant;
//     GoogleCloudPlatform/scion#6015 broker harvest produces "raw_copy_tar").
//   - method == "": sniff the first 512 bytes for SQLite magic vs USTAR tar
//     magic ("ustar" at offset 257).
//   - any other method: rejected as unsupported.
func materializeSnapshot(
	ctx context.Context,
	r io.Reader,
	method string,
	declaredSize int64,
	convID string,
	workDir string,
	maxBytes int64,
) (*materializedSnapshot, error) {
	if r == nil {
		return nil, errors.New("nil snapshot reader")
	}
	if strings.TrimSpace(workDir) == "" {
		return nil, errors.New("snapshot requires non-empty WorkDir")
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxSnapshotBytes
	}
	if declaredSize > maxBytes {
		return nil, fmt.Errorf("snapshot declared size %d exceeds max limit %d", declaredSize, maxBytes)
	}

	resolvedMethod := strings.TrimSpace(method)
	switch resolvedMethod {
	case "", SnapshotMethodVacuumInto, SnapshotMethodRawCopyTar:
		// valid or auto-sniff
	case telemetrycontract.TrajectorySnapshotMethodRawCopy:
		return nil, fmt.Errorf("unsupported snapshot_method %q (expected %q or %q)", resolvedMethod, SnapshotMethodVacuumInto, SnapshotMethodRawCopyTar)
	default:
		return nil, fmt.Errorf("unsupported snapshot_method %q", resolvedMethod)
	}

	// Read up to 512 bytes to inspect magic when method is omitted (and to
	// fail fast on empty/non-SQLite vacuum_into inputs).
	var headBuf [512]byte
	headN, headErr := io.ReadFull(r, headBuf[:])
	if headErr != nil && !errors.Is(headErr, io.EOF) && !errors.Is(headErr, io.ErrUnexpectedEOF) {
		return nil, fmt.Errorf("read snapshot header: %w", headErr)
	}
	if headN == 0 {
		return nil, errors.New("empty snapshot stream")
	}
	head := headBuf[:headN]
	combined := io.MultiReader(bytes.NewReader(head), r)

	if resolvedMethod == "" {
		if len(head) >= len(sqliteMagic) && bytes.Equal(head[:len(sqliteMagic)], sqliteMagic) {
			resolvedMethod = SnapshotMethodVacuumInto
		} else if isTarHeader(head) {
			resolvedMethod = SnapshotMethodRawCopyTar
		} else {
			return nil, errors.New("unrecognized snapshot format (neither SQLite nor raw_copy_tar)")
		}
	}

	tmpDir, err := os.MkdirTemp(workDir, "agy-snap-*")
	if err != nil {
		return nil, fmt.Errorf("create snapshot temp dir: %w", err)
	}
	if err := os.Chmod(tmpDir, 0o700); err != nil { //winsec:not-protection private converter temp dir
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("chmod snapshot temp dir: %w", err)
	}
	cleanup := func() {
		_ = os.RemoveAll(tmpDir)
	}

	dbFileName := safeDBStem(convID) + ".db"
	dbPath := filepath.Join(tmpDir, dbFileName)

	switch resolvedMethod {
	case SnapshotMethodVacuumInto:
		if len(head) < len(sqliteMagic) || !bytes.Equal(head[:len(sqliteMagic)], sqliteMagic) {
			cleanup()
			return nil, errors.New("vacuum_into snapshot does not start with SQLite header")
		}
		if err := writeBoundedFile(ctx, dbPath, combined, maxBytes); err != nil {
			cleanup()
			return nil, fmt.Errorf("materialize vacuum_into snapshot: %w", err)
		}
		return &materializedSnapshot{
			DBPath:  dbPath,
			HasWAL:  false,
			Method:  SnapshotMethodVacuumInto,
			cleanup: cleanup,
		}, nil

	case SnapshotMethodRawCopyTar:
		hasWAL, err := unpackRawCopyTar(ctx, combined, dbPath, maxBytes)
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("unpack raw_copy_tar: %w", err)
		}
		return &materializedSnapshot{
			DBPath:  dbPath,
			HasWAL:  hasWAL,
			Method:  SnapshotMethodRawCopyTar,
			cleanup: cleanup,
		}, nil

	default:
		cleanup()
		return nil, fmt.Errorf("unsupported snapshot_method %q", resolvedMethod)
	}
}

// isTarHeader checks whether a 512-byte header block carries a POSIX USTAR or
// GNU tar magic field at offset 257.
func isTarHeader(head []byte) bool {
	if len(head) < 263 {
		return false
	}
	return bytes.Equal(head[257:262], []byte("ustar"))
}

// unpackRawCopyTar extracts a deterministic raw_copy_tar archive into dbPath
// (and dbPath+"-wal" if a "wal" member is present).
//
// Security invariants (P6 §S4):
//   - Only exact member names "db" and "wal" are permitted (no paths, no
//     traversal, no leading "./", no extra members, no duplicates).
//   - Only regular file entries (TypeReg / TypeRegA) are permitted (no
//     symlinks, hard links, directories, or device nodes).
//   - Both raw archive bytes and extracted member bytes are bounded by maxBytes.
//   - Member "db" is mandatory and must begin with the SQLite 3 header magic.
func unpackRawCopyTar(ctx context.Context, r io.Reader, dbPath string, maxBytes int64) (hasWAL bool, err error) {
	limitedStream := io.LimitReader(r, maxBytes+1)
	tr := tar.NewReader(limitedStream)

	var (
		seenDB         bool
		seenWAL        bool
		totalExtracted int64
	)

	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return false, fmt.Errorf("read tar header: %w", err)
		}

		// Refuse non-regular entries (symlinks, hard links, dirs, FIFOs, etc.).
		// Go's tar.Reader normalizes legacy NUL ('\x00') typeflags to tar.TypeReg.
		if hdr.Typeflag != tar.TypeReg {
			return false, fmt.Errorf("refused non-regular tar member %q (type %q)", hdr.Name, hdr.Typeflag)
		}

		// Refuse any member name other than exact "db" or "wal".
		var dstPath string
		switch hdr.Name {
		case "db":
			if seenDB {
				return false, errors.New("duplicate tar member \"db\"")
			}
			seenDB = true
			dstPath = dbPath
		case "wal":
			if seenWAL {
				return false, errors.New("duplicate tar member \"wal\"")
			}
			seenWAL = true
			hasWAL = true
			dstPath = dbPath + "-wal"
		default:
			return false, fmt.Errorf("refused tar member %q (only \"db\" and \"wal\" allowed)", hdr.Name)
		}

		if hdr.Size < 0 {
			return false, fmt.Errorf("negative size %d for tar member %q", hdr.Size, hdr.Name)
		}
		if hdr.Size > maxBytes || totalExtracted > maxBytes-hdr.Size {
			return false, fmt.Errorf("tar member %q size %d exceeds max snapshot limit %d", hdr.Name, hdr.Size, maxBytes)
		}

		if err := writeExactFile(ctx, dstPath, tr, hdr.Size); err != nil {
			return false, fmt.Errorf("extract tar member %q: %w", hdr.Name, err)
		}
		totalExtracted += hdr.Size
	}

	if !seenDB {
		return false, errors.New("raw_copy_tar missing required \"db\" member")
	}

	// Verify the extracted "db" starts with SQLite 3 magic before handing it to SQLite.
	f, err := os.Open(dbPath)
	if err != nil {
		return false, fmt.Errorf("open extracted db: %w", err)
	}
	var magic [16]byte
	n, rerr := io.ReadFull(f, magic[:])
	_ = f.Close()
	if rerr != nil || n < len(sqliteMagic) || !bytes.Equal(magic[:], sqliteMagic) {
		return false, errors.New("extracted \"db\" member does not start with SQLite header")
	}

	return hasWAL, nil
}

func writeBoundedFile(ctx context.Context, dstPath string, r io.Reader, maxBytes int64) error {
	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	var written int64
	buf := make([]byte, 32*1024)
	for {
		if err := ctx.Err(); err != nil {
			_ = f.Close()
			return err
		}
		n, rerr := r.Read(buf)
		if n > 0 {
			written += int64(n)
			if written > maxBytes {
				_ = f.Close()
				return fmt.Errorf("snapshot size exceeds limit %d bytes", maxBytes)
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				_ = f.Close()
				return werr
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			_ = f.Close()
			return rerr
		}
	}
	return f.Close()
}

func writeExactFile(ctx context.Context, dstPath string, r io.Reader, expected int64) error {
	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	var written int64
	buf := make([]byte, 32*1024)
	remaining := expected
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			_ = f.Close()
			return err
		}
		toRead := len(buf)
		if int64(toRead) > remaining {
			toRead = int(remaining)
		}
		n, rerr := r.Read(buf[:toRead])
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				_ = f.Close()
				return werr
			}
			written += int64(n)
			remaining -= int64(n)
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) && remaining == 0 {
				break
			}
			_ = f.Close()
			if errors.Is(rerr, io.EOF) {
				return fmt.Errorf("truncated member: got %d of %d bytes", written, expected)
			}
			return rerr
		}
	}
	return f.Close()
}

// checkSQLiteIntegrity runs PRAGMA integrity_check(1) on dbPath.
//
// When hasWAL is true (an unpacked raw_copy_tar with a companion -wal file in
// our private throwaway temp dir), the database is opened read-write first so
// SQLite can create the -shm index and replay the WAL before running
// PRAGMA integrity_check(1). Subsequent decoding by agydecode opens the file
// read-only.
func checkSQLiteIntegrity(ctx context.Context, dbPath string, hasWAL bool) error {
	dsn, err := buildSQLiteDSN(dbPath, !hasWAL)
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open sqlite for integrity_check: %w", err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)

	var result string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&result); err != nil {
		return fmt.Errorf("PRAGMA integrity_check failed: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(result), "ok") {
		return fmt.Errorf("PRAGMA integrity_check reported corruption: %s", result)
	}
	return nil
}

func buildSQLiteDSN(dbPath string, readOnly bool) (string, error) {
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return "", fmt.Errorf("resolve sqlite path: %w", err)
	}
	slashed := filepath.ToSlash(abs)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	u := url.URL{
		Scheme: "file",
		Path:   slashed,
	}
	q := u.Query()
	if readOnly {
		q.Set("mode", "ro")
	}
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", integrityBusyTimeoutMs))
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// safeDBStem produces a filesystem-safe, collision-resistant filename stem
// derived from convID so unpacked temp DBs work on all platforms (including
// Windows) and never collide across conversations.
func safeDBStem(convID string) string {
	sum := sha256.Sum256([]byte(convID))
	suffix := hex.EncodeToString(sum[:6])
	var b strings.Builder
	for _, r := range convID {
		if b.Len() >= 48 {
			break
		}
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "conv-" + suffix
	}
	return b.String() + "-" + suffix
}
