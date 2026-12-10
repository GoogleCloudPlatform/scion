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

package opencode

import (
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
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	_ "modernc.org/sqlite" // Pure-Go SQLite driver ("sqlite")
)

const (
	// SnapshotMethodAllowlistCopy is the manifest snapshot_method for an
	// in-container SQLite table-allowlist copy snapshot produced by #11566.
	SnapshotMethodAllowlistCopy = telemetrycontract.TrajectorySnapshotMethodAllowlistCopy

	// defaultMaxSnapshotBytes caps the size of a single snapshot DB so hostile
	// inputs cannot exhaust local disk in the converter sandbox.
	defaultMaxSnapshotBytes int64 = 512 << 20 // 512 MiB

	// defaultMaxWorkDirBytes bounds cumulative snapshot bytes materialized
	// into WorkDir across all DB artifacts in a single run (2 GiB).
	defaultMaxWorkDirBytes int64 = telemetrycontract.DefaultTrajectoryMaxRunRawBytes

	integrityBusyTimeoutMs = 2000
)

var (
	sqliteMagic    = []byte("SQLite format 3\x00")
	requiredTables = []string{"session_v2", "session_message", "session_part"}
)

// materializedSnapshot holds a snapshot DB unpacked into a private temporary
// directory owned by the converter, ready for integrity checking and decoding.
type materializedSnapshot struct {
	DBPath  string
	Method  string
	cleanup func()
}

func (m *materializedSnapshot) Close() {
	if m != nil && m.cleanup != nil {
		m.cleanup()
		m.cleanup = nil
	}
}

// materializeSnapshot reads an allowlist_copy SQLite snapshot stream from r
// and writes it into a private 0700 subdirectory of workDir.
//
// workDir MUST be non-empty (supplied via convert.Input.WorkDir); if empty,
// materializeSnapshot returns an error without writing anywhere on disk.
//
// Dispatch rules:
//   - method == "allowlist_copy": single SQLite 3 file; must start with SQLite
//     magic and match declaredSize when declaredSize > 0.
//   - method == "": accepted only when the stream begins with the 16-byte
//     SQLite 3 header (supports unit/kittest callers omitting SnapshotMethod).
//   - any other non-empty method (including "vacuum_into", "raw_copy",
//     "raw_copy_tar"): rejected fail-closed.
func materializeSnapshot(
	ctx context.Context,
	r io.Reader,
	method string,
	declaredSize int64,
	relPath string,
	workDir string,
	maxBytes int64,
	remainingWorkDirBytes *int64,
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
	effectiveMax := maxBytes
	if remainingWorkDirBytes != nil {
		if *remainingWorkDirBytes <= 0 {
			return nil, errors.New("snapshot WorkDir byte budget exhausted")
		}
		if *remainingWorkDirBytes < effectiveMax {
			effectiveMax = *remainingWorkDirBytes
		}
	}
	if declaredSize > effectiveMax {
		return nil, fmt.Errorf("snapshot declared size %d exceeds max limit %d", declaredSize, effectiveMax)
	}
	if declaredSize > 0 && declaredSize < effectiveMax {
		effectiveMax = declaredSize
	}

	resolvedMethod := strings.TrimSpace(method)
	switch resolvedMethod {
	case "", SnapshotMethodAllowlistCopy:
		// valid
	default:
		return nil, fmt.Errorf("unsupported snapshot_method %q (expected %q)", resolvedMethod, SnapshotMethodAllowlistCopy)
	}

	// Read up to 512 bytes to verify SQLite 3 magic before touching disk.
	var headBuf [512]byte
	headN, headErr := io.ReadFull(r, headBuf[:])
	if headErr != nil && !errors.Is(headErr, io.EOF) && !errors.Is(headErr, io.ErrUnexpectedEOF) {
		return nil, fmt.Errorf("read snapshot header: %w", headErr)
	}
	if headN == 0 {
		return nil, errors.New("empty snapshot stream")
	}
	head := headBuf[:headN]
	if len(head) < len(sqliteMagic) || !bytes.Equal(head[:len(sqliteMagic)], sqliteMagic) {
		return nil, errors.New("allowlist_copy snapshot does not start with SQLite header")
	}

	combined := io.MultiReader(bytes.NewReader(head), r)

	tmpDir, err := os.MkdirTemp(workDir, "oc-snap-*")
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

	dbPath := filepath.Join(tmpDir, safeDBStem(relPath)+".db")
	written, err := writeBoundedFile(ctx, dbPath, combined, effectiveMax)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("materialize allowlist_copy snapshot: %w", err)
	}
	if declaredSize > 0 && written != declaredSize {
		cleanup()
		return nil, fmt.Errorf("allowlist_copy snapshot size %d does not match declared File.Size %d", written, declaredSize)
	}
	if remainingWorkDirBytes != nil {
		*remainingWorkDirBytes -= written
	}
	return &materializedSnapshot{
		DBPath:  dbPath,
		Method:  SnapshotMethodAllowlistCopy,
		cleanup: cleanup,
	}, nil
}

func writeBoundedFile(ctx context.Context, dstPath string, r io.Reader, maxBytes int64) (int64, error) {
	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	var written int64
	buf := make([]byte, 32*1024)
	for {
		if err := ctx.Err(); err != nil {
			_ = f.Close()
			return written, err
		}
		n, rerr := r.Read(buf)
		if n > 0 {
			written += int64(n)
			if written > maxBytes {
				_ = f.Close()
				return written, fmt.Errorf("snapshot size exceeds limit %d bytes", maxBytes)
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				_ = f.Close()
				return written, werr
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			_ = f.Close()
			return written, rerr
		}
	}
	return written, f.Close()
}

// openAndValidateSQLite opens dbPath read-only with query_only=1, runs
// PRAGMA integrity_check(1), and verifies that required OpenCode 2.x tables
// (session_v2, session_message, session_part) exist.
func openAndValidateSQLite(ctx context.Context, dbPath string) (*sql.DB, error) {
	dsn, err := buildSQLiteDSN(dbPath)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite snapshot: %w", err)
	}
	db.SetMaxOpenConns(1)

	var result string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&result); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("PRAGMA integrity_check failed: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(result), "ok") {
		_ = db.Close()
		return nil, fmt.Errorf("PRAGMA integrity_check reported corruption: %s", result)
	}

	rows, err := db.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'table'")
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("query sqlite_master: %w", err)
	}
	present := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			_ = db.Close()
			return nil, fmt.Errorf("scan sqlite_master: %w", err)
		}
		present[name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		_ = db.Close()
		return nil, fmt.Errorf("iterate sqlite_master: %w", err)
	}
	_ = rows.Close()

	var missing []string
	for _, tbl := range requiredTables {
		if !present[tbl] {
			missing = append(missing, tbl)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		_ = db.Close()
		return nil, fmt.Errorf("missing required OpenCode 2.x tables: %s", strings.Join(missing, ", "))
	}
	return db, nil
}

func buildSQLiteDSN(dbPath string) (string, error) {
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
	q.Set("mode", "ro")
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", integrityBusyTimeoutMs))
	q.Add("_pragma", "query_only(1)")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// safeDBStem produces a filesystem-safe, collision-resistant filename stem
// derived from relPath so unpacked temp DBs work on all platforms.
func safeDBStem(relPath string) string {
	sum := sha256.Sum256([]byte(relPath))
	suffix := hex.EncodeToString(sum[:6])
	base := filepath.Base(relPath)
	base = strings.TrimSuffix(base, filepath.Ext(base))
	var b strings.Builder
	for _, r := range base {
		if b.Len() >= 32 {
			break
		}
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "opencode-" + suffix
	}
	return b.String() + "-" + suffix
}

// sanitizeSnapshotError strips materialized temp paths (dbPath, its oc-snap-*
// parent directory, and workDir) from an error string before recording it in
// session_meta.stats.parse_error so output is strictly deterministic across
// distinct WorkDirs and never leaks host paths.
func sanitizeSnapshotError(msg, dbPath, workDir, stableName string) string {
	if msg == "" {
		return ""
	}
	if stableName == "" {
		stableName = "opencode.db"
	}
	replacePathVariants := func(s, target, repl string) string {
		if target == "" {
			return s
		}
		candidates := []string{target}
		if cleaned := filepath.Clean(target); cleaned != target {
			candidates = append(candidates, cleaned)
		}
		if abs, err := filepath.Abs(target); err == nil && abs != target {
			candidates = append(candidates, abs)
		}
		for _, c := range candidates {
			s = strings.ReplaceAll(s, c, repl)
			if slashed := filepath.ToSlash(c); slashed != c {
				s = strings.ReplaceAll(s, slashed, repl)
			}
		}
		return s
	}

	out := msg
	if dbPath != "" {
		out = replacePathVariants(out, dbPath, stableName)
		out = replacePathVariants(out, filepath.Dir(dbPath), "<snapshot-dir>")
	}
	if workDir != "" {
		out = replacePathVariants(out, workDir, "<workdir>")
	}
	const prefix = "oc-snap-"
	for {
		idx := strings.Index(out, prefix)
		if idx < 0 {
			break
		}
		end := idx + len(prefix)
		for end < len(out) {
			b := out[end]
			if (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '-' || b == '_' || b == '.' {
				end++
				continue
			}
			break
		}
		out = out[:idx] + "<snapshot-dir>" + out[end:]
	}
	return out
}
