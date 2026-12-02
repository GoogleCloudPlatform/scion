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

package maintenance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// SnapshotsDirName is the directory under the install root that holds the
// database snapshots taken before updates (design D1/D4).
const SnapshotsDirName = "snapshots"

// DefaultSnapshotKeep is how many database snapshots (and settings copies)
// are kept; older ones are removed after each new snapshot.
const DefaultSnapshotKeep = 5

// snapshotTimeFormat is the UTC timestamp in snapshot file names. It sorts
// chronologically as text.
const snapshotTimeFormat = "20060102T150405Z"

// Snapshot file name parts: hub-<fromVersion>-<ts>.db and
// settings-<ts>.yaml.
const (
	dbSnapshotPrefix       = "hub-"
	dbSnapshotSuffix       = ".db"
	settingsSnapshotPrefix = "settings-"
	settingsSnapshotSuffix = ".yaml"
	snapshotPartialSuffix  = ".partial"
)

// stalePartialAge is the age after which a leftover ".partial" snapshot
// file (from a hub killed during a snapshot) is removed even when no newer
// snapshot exists; no snapshot write takes this long.
const stalePartialAge = time.Hour

// DBSnapshotStatus says whether the hub can snapshot its database before an
// update, and where the snapshots go.
type DBSnapshotStatus struct {
	// Supported is false when no snapshot can be taken (a PostgreSQL or
	// in-memory database). Downgrades are then refused
	// (CodeDowngradeUnsupportedDriver); upgrades go ahead without one.
	Supported bool
	// Dir is the snapshot directory ("" when unsupported).
	Dir string
	// Reason says why snapshots are unsupported.
	Reason string
}

// DBSnapshotter takes the database snapshot the update executor writes
// before every update (design D4).
type DBSnapshotter interface {
	SnapshotStatus() DBSnapshotStatus
	// Snapshot writes a consistent copy of the database (and of the
	// settings file, when there is one) and returns the database copy's
	// path. fromVersion is the running version ("" for a git build). An
	// error means no usable snapshot was written.
	Snapshot(ctx context.Context, fromVersion string, logger io.Writer) (string, error)
}

// unsupportedDBSnapshotter is a DBSnapshotter for databases that cannot be
// snapshotted.
type unsupportedDBSnapshotter struct{ reason string }

// NewUnsupportedDBSnapshotter returns a DBSnapshotter that takes no
// snapshots, for the given reason.
func NewUnsupportedDBSnapshotter(reason string) DBSnapshotter {
	return unsupportedDBSnapshotter{reason: reason}
}

func (u unsupportedDBSnapshotter) SnapshotStatus() DBSnapshotStatus {
	return DBSnapshotStatus{Reason: u.reason}
}

func (u unsupportedDBSnapshotter) Snapshot(context.Context, string, io.Writer) (string, error) {
	return "", fmt.Errorf("database snapshots are not supported: %s", u.reason)
}

// SQLiteSnapshotOptions configures a SQLiteSnapshotter.
type SQLiteSnapshotOptions struct {
	// File is the path of the hub's SQLite database file. The snapshot
	// reads it through a private connection (OpenDB), never through the
	// hub's own single-connection handle (ptone/scion#7360).
	File string
	// OpenDB opens the private connection the snapshot reads File
	// through, and the snapshot closes it when done; default
	// openSnapshotSource (read-only, private cache, busy timeout). Tests
	// inject it.
	OpenDB func(file string) (*sql.DB, error)
	// Dir is the snapshot directory; it is created (0700) when missing.
	Dir string
	// SettingsPath is the settings.yaml copied next to each snapshot. ""
	// or a missing file copies nothing.
	SettingsPath string
	// Keep is how many snapshots to keep; default DefaultSnapshotKeep.
	Keep int
	// FreeSpace returns the bytes available in a directory; default the
	// file system's figure for an unprivileged user. Tests inject it.
	FreeSpace func(dir string) (uint64, error)
	// Now is the clock for snapshot names and for the stale-partial cutoff
	// (pruneStalePartials); default time.Now. Snapshot reads it once per
	// snapshot.
	Now func() time.Time
}

// SQLiteSnapshotter snapshots a SQLite database with VACUUM INTO on a
// private read-only connection, which is consistent while the hub keeps
// running: in WAL mode the copy is one read transaction, so the hub's
// writer is never blocked.
type SQLiteSnapshotter struct {
	file      string
	openDB    func(string) (*sql.DB, error)
	dir       string
	settings  string
	keep      int
	freeSpace func(string) (uint64, error)
	// freeSpaceOK is false when free space cannot be read here (the
	// platform default always fails), so no snapshot can be taken.
	freeSpaceOK bool
	now         func() time.Time
	// beforeVacuum, when set in tests, runs inside writeAtomically after the
	// ".partial" file is created and right before VACUUM INTO executes.
	beforeVacuum func(tmp string)
}

// NewSQLiteSnapshotter returns a SQLiteSnapshotter configured from opts.
func NewSQLiteSnapshotter(opts SQLiteSnapshotOptions) *SQLiteSnapshotter {
	s := &SQLiteSnapshotter{
		file:        opts.File,
		openDB:      opts.OpenDB,
		dir:         opts.Dir,
		settings:    opts.SettingsPath,
		keep:        opts.Keep,
		freeSpace:   opts.FreeSpace,
		freeSpaceOK: opts.FreeSpace != nil || freeDiskSpaceSupported,
		now:         opts.Now,
	}
	if s.keep <= 0 {
		s.keep = DefaultSnapshotKeep
	}
	if s.freeSpace == nil {
		s.freeSpace = freeDiskSpace
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.openDB == nil {
		s.openDB = openSnapshotSource
	}
	return s
}

// snapshotBusyTimeout is how long the snapshot connection waits on a lock
// the hub holds briefly (a WAL checkpoint) before failing.
const snapshotBusyTimeout = 5 * time.Second

// openSnapshotSource opens the private connection a snapshot reads the
// database file through (ptone/scion#7360). It never shares the hub's
// connection: the hub's pool has a single connection, and a copy of a
// large database on it stalled every request for tens of seconds.
//
//   - mode=ro: the snapshot cannot write the hub's database. VACUUM INTO
//     still writes its target, which SQLite opens read-write regardless.
//     Not PRAGMA query_only: it refuses every write transaction on the
//     connection, including VACUUM INTO's writes to its target. A
//     read-only reader of a WAL database needs the -wal and -shm files
//     (or a writable directory); a running hub keeps both.
//   - cache=private: the hub opens its connection with cache=shared. A
//     connection in the same shared cache would take table locks against
//     the hub's writer instead of reading a WAL snapshot.
//   - busy_timeout: wait out a checkpoint rather than fail at once.
//
// The driver ("sqlite", modernc.org/sqlite) is registered by pkg/ent/entc,
// which opens the hub's database. The DSN is never logged.
func openSnapshotSource(file string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", snapshotSourceDSN(file))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// snapshotSourceDSN is the read-only SQLite URI of file for
// openSnapshotSource. The path is made absolute and percent-escaped, so a
// '?', '#' or '%' in it is part of the path, not of the URI's query.
func snapshotSourceDSN(file string) string {
	if abs, err := filepath.Abs(file); err == nil {
		file = abs
	}
	path := (&url.URL{Path: rootedURIPath(filepath.ToSlash(file), filepath.IsAbs(file))}).EscapedPath()
	return fmt.Sprintf("file:%s?mode=ro&cache=private&_pragma=busy_timeout(%d)",
		path, snapshotBusyTimeout.Milliseconds())
}

// rootedURIPath returns the slash path p of an absolute path (abs) as an
// absolute URI path: one that does not start with "/" (a Windows drive path
// such as "C:/data") gets one leading "/", which SQLite removes again before
// a drive letter. A relative path is returned as it is.
// Windows UNC paths are not supported (they would become a URI authority,
// which SQLite refuses); SnapshotStatus reports snapshots unsupported on Windows.
func rootedURIPath(p string, abs bool) string {
	if !abs || strings.HasPrefix(p, "/") {
		return p
	}
	return "/" + p
}

// SnapshotStatus implements DBSnapshotter. Snapshots are unsupported on a
// platform where the free disk space cannot be read: the disk check would
// refuse every snapshot.
func (s *SQLiteSnapshotter) SnapshotStatus() DBSnapshotStatus {
	if !s.freeSpaceOK {
		return DBSnapshotStatus{Reason: "free disk space cannot be read on this platform"}
	}
	return DBSnapshotStatus{Supported: true, Dir: s.dir}
}

// Snapshot implements DBSnapshotter. It refuses when the free space in the
// snapshot directory is less than twice the database size, writes
// hub-<fromVersion>-<ts>.db through a ".partial" file renamed when
// complete (so a snapshot is never partial), copies the settings file to
// settings-<ts>.yaml the same way, then keeps only the newest Keep of each.
// Files are created 0600: the database and settings hold secrets.
//
// The size check and VACUUM INTO run on a private read-only connection
// (OpenDB, see writeDBSnapshot), closed as soon as the copy is written, so
// the hub keeps serving requests during the copy (ptone/scion#7360). The
// start, duration, size and outcome of the copy go to the run log and to
// the server log.
//
// Leftover ".partial" files of a killed snapshot are removed first
// (pruneStalePartials), so they do not count against the free space.
//
// Windows: plain os.OpenFile(0600)/MkdirAll(0700) protect nothing there
// (docs-repo/agents/windows-platform-seams.md), which is acceptable because
// no snapshot is ever written on Windows: freeDiskSpace fails closed there
// and SnapshotStatus reports snapshots unsupported.
func (s *SQLiteSnapshotter) Snapshot(ctx context.Context, fromVersion string, logger io.Writer) (string, error) {
	if s.file == "" || s.dir == "" {
		return "", errors.New("database snapshot is not configured")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return "", fmt.Errorf("create snapshot directory %s: %w", s.dir, err)
	}
	// One reading of the injected clock dates both the stale-partial
	// cutoff and the snapshot's name.
	now := s.now()
	removed, err := pruneStalePartials(s.dir, now)
	for _, name := range removed {
		_, _ = fmt.Fprintf(logger, "Removed a leftover partial snapshot %s\n", name)
	}
	if err != nil {
		_, _ = fmt.Fprintf(logger, "Warning: removing leftover partial snapshots failed: %v\n", err)
	}
	ts := now.UTC().Format(snapshotTimeFormat)
	dbPath := filepath.Join(s.dir, dbSnapshotPrefix+snapshotVersionLabel(fromVersion)+"-"+ts+dbSnapshotSuffix)
	if err := s.writeDBSnapshot(ctx, dbPath, logger); err != nil {
		return "", err
	}

	if s.settings != "" {
		settingsPath := filepath.Join(s.dir, settingsSnapshotPrefix+ts+settingsSnapshotSuffix)
		copied, err := copySettingsFile(s.settings, settingsPath)
		switch {
		case err != nil:
			return "", fmt.Errorf("copy the settings file next to the database snapshot: %w", err)
		case copied:
			_, _ = fmt.Fprintf(logger, "Settings copied: %s\n", settingsPath)
		default:
			_, _ = fmt.Fprintf(logger, "No settings file at %s; nothing copied.\n", s.settings)
		}
	}

	for _, kind := range [][2]string{{dbSnapshotPrefix, dbSnapshotSuffix}, {settingsSnapshotPrefix, settingsSnapshotSuffix}} {
		removed, err := pruneSnapshots(s.dir, kind[0], kind[1], s.keep)
		for _, name := range removed {
			_, _ = fmt.Fprintf(logger, "Removed old snapshot %s\n", name)
		}
		if err != nil {
			// The new snapshot is in place; an old one left behind only
			// costs disk space.
			_, _ = fmt.Fprintf(logger, "Warning: removing old snapshots failed: %v\n", err)
		}
	}
	return dbPath, nil
}

// writeDBSnapshot writes the database snapshot to dbPath. It owns the
// private source connection (OpenDB): it opens it, reads the database size,
// refuses when the free space in the snapshot directory is less than twice
// that size, runs VACUUM INTO, and closes the connection before it returns,
// so the connection is never held during the settings copy or pruning.
func (s *SQLiteSnapshotter) writeDBSnapshot(ctx context.Context, dbPath string, logger io.Writer) error {
	db, err := s.openDB(s.file)
	if err != nil {
		return fmt.Errorf("open the database for the snapshot: %w", err)
	}
	defer func() { _ = db.Close() }()
	size, err := sqliteDatabaseSize(ctx, db)
	if err != nil {
		return err
	}
	free, err := s.freeSpace(s.dir)
	if err != nil {
		return fmt.Errorf("read the free disk space in %s: %w", s.dir, err)
	}
	if need := 2 * size; free < need {
		return fmt.Errorf("not enough free disk space for the database snapshot: %d bytes available in %s, "+
			"at least %d needed (twice the database size of %d bytes); free some space (older snapshots in %s can be removed) and retry",
			free, s.dir, need, size, s.dir)
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("database snapshot %s: %w", dbPath, err)
	}
	log := logging.Subsystem("hub.maintenance.db-snapshot")
	_, _ = fmt.Fprintf(logger, "Writing a database snapshot of %d bytes; the hub keeps serving requests meanwhile.\n", size)
	log.Info("Database snapshot started", "bytes", size, "path", dbPath)
	start := time.Now()
	// writeAtomically hands VACUUM INTO an existing, empty .partial file.
	// SQLite allows that: "The file named by the INTO clause must not
	// previously exist, or else it must be an empty file"
	// (https://www.sqlite.org/lang_vacuum.html).
	err = writeAtomically(dbPath, func(tmp string) error {
		if s.beforeVacuum != nil {
			s.beforeVacuum(tmp)
		}
		_, err := db.ExecContext(ctx, "VACUUM INTO ?", tmp)
		return err
	})
	elapsed := time.Since(start).Round(time.Millisecond)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
			err = fmt.Errorf("%w (%w)", ctxErr, err)
		}
		log.Warn("Database snapshot failed", "outcome", "failed", "bytes", size, "duration", elapsed,
			"path", dbPath, "error", err)
		return fmt.Errorf("database snapshot %s: %w", dbPath, err)
	}
	log.Info("Database snapshot written", "outcome", "ok", "bytes", size, "duration", elapsed, "path", dbPath)
	_, _ = fmt.Fprintf(logger, "Database snapshot written: %s (%d bytes in the database, %s)\n",
		dbPath, size, elapsed)
	return nil
}

// sqliteDatabaseSize is the database's size in bytes (pages × page size).
func sqliteDatabaseSize(ctx context.Context, db *sql.DB) (uint64, error) {
	var pages, pageSize int64
	if err := db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages); err != nil {
		return 0, fmt.Errorf("read the database size: %w", err)
	}
	if err := db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil {
		return 0, fmt.Errorf("read the database page size: %w", err)
	}
	if pages < 0 || pageSize < 0 {
		return 0, fmt.Errorf("read the database size: invalid page count %d or size %d", pages, pageSize)
	}
	return uint64(pages) * uint64(pageSize), nil
}

// snapshotVersionLabel is the version as it appears in a snapshot name:
// "git" for a git build, any character outside [A-Za-z0-9._-] replaced.
func snapshotVersionLabel(v string) string {
	if v == "" {
		return "git"
	}
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			return r
		default:
			return '_'
		}
	}, v)
}

// writeAtomically creates path+".partial" exclusively (0600), lets fill
// write it, then renames it to path. On failure the partial file is
// removed. An existing partial file (another snapshot in progress, or a
// killed one) fails the call.
//
// The partial file is created up front, empty, rather than left for fill
// to create: O_EXCL claims the name, so two writers can never fill the
// same file, and the 0600 mode is set at creation (fill's writer, such as
// SQLite's VACUUM INTO, keeps an existing file's mode instead of applying
// its own). VACUUM INTO accepts an existing target only when it is empty,
// which this file is.
func writeAtomically(path string, fill func(tmp string) error) error {
	tmp := path + snapshotPartialSuffix
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	err = f.Close()
	if err == nil {
		err = fill(tmp)
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// copySettingsFile copies src to dst (0600, atomically). copied is false
// when src does not exist.
func copySettingsFile(src, dst string) (copied bool, err error) {
	in, err := os.Open(src)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = in.Close() }()
	err = writeAtomically(dst, func(tmp string) error {
		out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, in)
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		return err
	})
	return err == nil, err
}

// pruneStalePartials removes the ".partial" files in dir that a killed
// snapshot left behind: those older than stalePartialAge, or older than the
// newest completed snapshot (a later snapshot finished, so they are not in
// use). It returns the names removed.
func pruneStalePartials(dir string, now time.Time) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var newest time.Time
	type partial struct {
		name string
		mod  time.Time
	}
	var partials []partial
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		name := e.Name()
		switch {
		case strings.HasSuffix(name, snapshotPartialSuffix):
			partials = append(partials, partial{name: name, mod: info.ModTime()})
		case strings.HasPrefix(name, dbSnapshotPrefix) && strings.HasSuffix(name, dbSnapshotSuffix):
			if info.ModTime().After(newest) {
				newest = info.ModTime()
			}
		}
	}
	var removed []string
	var errs []error
	for _, p := range partials {
		if now.Sub(p.mod) < stalePartialAge && !p.mod.Before(newest) {
			continue // possibly in use
		}
		if err := os.Remove(filepath.Join(dir, p.name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
			continue
		}
		removed = append(removed, p.name)
	}
	return removed, errors.Join(errs...)
}

// pruneSnapshots removes all but the newest keep files named
// <prefix>...-<ts><suffix> in dir (ordered by their timestamp) and returns
// the names removed.
func pruneSnapshots(dir, prefix, suffix string, keep int) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	type snap struct{ name, ts string }
	var snaps []snap
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() || !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix) {
			continue
		}
		stem := strings.TrimSuffix(name, suffix)
		ts := stem[strings.LastIndex(stem, "-")+1:]
		if _, err := time.Parse(snapshotTimeFormat, ts); err != nil {
			continue // not a snapshot this code wrote
		}
		snaps = append(snaps, snap{name: name, ts: ts})
	}
	if len(snaps) <= keep {
		return nil, nil
	}
	sort.Slice(snaps, func(i, j int) bool {
		if snaps[i].ts != snaps[j].ts {
			return snaps[i].ts > snaps[j].ts
		}
		return snaps[i].name > snaps[j].name
	})
	var removed []string
	var errs []error
	for _, sn := range snaps[keep:] {
		if err := os.Remove(filepath.Join(dir, sn.name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
			continue
		}
		removed = append(removed, sn.name)
	}
	return removed, errors.Join(errs...)
}
