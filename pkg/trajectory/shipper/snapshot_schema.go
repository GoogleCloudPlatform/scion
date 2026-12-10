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

package shipper

import (
	"archive/tar"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// SchemaProfileAntigravity identifies the expected SQLite schema for
// Antigravity conversation databases (.gemini/antigravity-cli/conversations).
const SchemaProfileAntigravity = "antigravity"

type snapshotSchemaProfileCtxKey struct{}

// ErrSnapshotSchemaMismatch is returned when a SQLite database's tables or
// columns do not match the expected schema profile. The shipper skips the
// database with a warning log and counter rather than snapshotting it.
var ErrSnapshotSchemaMismatch = errors.New("shipper: sqlite database schema does not match expected schema")

// antigravityConversationDBNamePattern matches canonical lowercase UUID
// conversation database filenames produced by Antigravity (<uuid>.db).
var antigravityConversationDBNamePattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\.db$`)

// pinnedAntigravitySQLiteSchema defines the expected tables and columns of an
// Antigravity conversation database (verified against agy 1.5.28).
var pinnedAntigravitySQLiteSchema = map[string][]string{
	"battle_mode_infos": {
		"data",
		"idx",
	},
	"executor_metadata": {
		"data",
		"idx",
	},
	"gen_metadata": {
		"data",
		"idx",
		"size",
	},
	"parent_references": {
		"data",
		"idx",
	},
	"steps": {
		"error_details",
		"has_subtrajectory",
		"idx",
		"metadata",
		"permissions",
		"render_info",
		"status",
		"step_format",
		"step_payload",
		"step_type",
		"task_details",
	},
	"trajectory_meta": {
		"cascade_id",
		"source",
		"trajectory_id",
		"trajectory_type",
	},
	"trajectory_metadata_blob": {
		"data",
		"id",
	},
}

// PinnedAntigravitySQLiteSchema returns a defensive copy of the expected
// Antigravity conversation SQLite schema (table name -> sorted column names).
func PinnedAntigravitySQLiteSchema() map[string][]string {
	out := make(map[string][]string, len(pinnedAntigravitySQLiteSchema))
	for tbl, cols := range pinnedAntigravitySQLiteSchema {
		cp := make([]string, len(cols))
		copy(cp, cols)
		out[tbl] = cp
	}
	return out
}

// ExpectedSQLiteSchemaForProfile returns a defensive copy of the expected
// SQLite schema for the named profile, or (nil, false) if unknown.
func ExpectedSQLiteSchemaForProfile(profile string) (map[string][]string, bool) {
	switch profile {
	case SchemaProfileAntigravity:
		return PinnedAntigravitySQLiteSchema(), true
	default:
		return nil, false
	}
}

// WithSnapshotSchemaProfile attaches an expected SQLite schema profile name to
// ctx so SnapshotProducer implementations validate the database schema before
// running VACUUM INTO.
func WithSnapshotSchemaProfile(ctx context.Context, profile string) context.Context {
	return context.WithValue(ctx, snapshotSchemaProfileCtxKey{}, strings.TrimSpace(profile))
}

// SnapshotSchemaProfileFromContext extracts the schema profile name attached by
// WithSnapshotSchemaProfile, or "" if unset.
func SnapshotSchemaProfileFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(snapshotSchemaProfileCtxKey{}).(string)
	return v
}

// ValidateSQLiteSchema opens dbPath read-only and verifies that its non-internal
// schema objects match expected exactly. Any unexpected object type (such as
// views or triggers), any extra or missing table, or any extra or missing
// column returns an error wrapping ErrSnapshotSchemaMismatch.
func ValidateSQLiteSchema(ctx context.Context, dbPath string, expected map[string][]string) error {
	if strings.TrimSpace(dbPath) == "" {
		return errors.New("shipper: dbPath is required for SQLite schema validation")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	dsn := sqliteReadOnlyDSN(dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open sqlite source %s: %w", dbPath, err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, "PRAGMA trusted_schema = OFF"); err != nil {
		return fmt.Errorf("sqlite PRAGMA trusted_schema = OFF: %w", err)
	}
	return validateSQLiteSchemaDB(ctx, db, expected)
}

func validateSQLiteSchemaDB(ctx context.Context, db *sql.DB, expected map[string][]string) error {
	if len(expected) == 0 {
		return fmt.Errorf("%w: expected schema is empty", ErrSnapshotSchemaMismatch)
	}

	rows, err := db.QueryContext(ctx, `SELECT type, name FROM sqlite_master ORDER BY type ASC, name ASC`)
	if err != nil {
		return fmt.Errorf("query sqlite_master: %w", err)
	}
	actualTables := make(map[string]struct{})
	var tableNames []string
	for rows.Next() {
		var objType, name string
		if err := rows.Scan(&objType, &name); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan sqlite_master row: %w", err)
		}
		switch objType {
		case "table":
			if strings.HasPrefix(name, "sqlite_") {
				continue
			}
			actualTables[name] = struct{}{}
			tableNames = append(tableNames, name)
		case "index":
			// Indexes on expected tables (and sqlite_autoindex_*) are permitted.
		default:
			_ = rows.Close()
			return fmt.Errorf("%w: unexpected schema object %s %q", ErrSnapshotSchemaMismatch, objType, name)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate sqlite_master: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close sqlite_master rows: %w", err)
	}

	for _, tbl := range tableNames {
		if _, ok := expected[tbl]; !ok {
			return fmt.Errorf("%w: unexpected table %q", ErrSnapshotSchemaMismatch, tbl)
		}
	}

	expectedNames := make([]string, 0, len(expected))
	for tbl := range expected {
		expectedNames = append(expectedNames, tbl)
	}
	sort.Strings(expectedNames)

	for _, tbl := range expectedNames {
		if _, ok := actualTables[tbl]; !ok {
			return fmt.Errorf("%w: missing expected table %q", ErrSnapshotSchemaMismatch, tbl)
		}
	}

	for _, tbl := range expectedNames {
		wantCols := make(map[string]struct{}, len(expected[tbl]))
		for _, c := range expected[tbl] {
			wantCols[c] = struct{}{}
		}
		quoted := quoteSQLiteIdent(tbl)
		colRows, err := db.QueryContext(ctx, "PRAGMA table_xinfo("+quoted+")")
		if err != nil {
			return fmt.Errorf("inspect columns for table %q: %w", tbl, err)
		}
		seenCols := make(map[string]struct{}, len(wantCols))
		for colRows.Next() {
			var (
				cid       int
				colName   string
				colType   sql.NullString
				notNull   int
				dfltValue sql.NullString
				pk        int
				hidden    int
			)
			if err := colRows.Scan(&cid, &colName, &colType, &notNull, &dfltValue, &pk, &hidden); err != nil {
				_ = colRows.Close()
				return fmt.Errorf("scan table_xinfo for %q: %w", tbl, err)
			}
			if _, ok := wantCols[colName]; !ok {
				_ = colRows.Close()
				return fmt.Errorf("%w: unexpected column %q on table %q", ErrSnapshotSchemaMismatch, colName, tbl)
			}
			seenCols[colName] = struct{}{}
		}
		if err := colRows.Err(); err != nil {
			_ = colRows.Close()
			return fmt.Errorf("iterate table_xinfo for %q: %w", tbl, err)
		}
		if err := colRows.Close(); err != nil {
			return fmt.Errorf("close table_xinfo for %q: %w", tbl, err)
		}
		sortedWant := make([]string, len(expected[tbl]))
		copy(sortedWant, expected[tbl])
		sort.Strings(sortedWant)
		for _, colName := range sortedWant {
			if _, ok := seenCols[colName]; !ok {
				return fmt.Errorf("%w: missing expected column %q on table %q", ErrSnapshotSchemaMismatch, colName, tbl)
			}
		}
	}

	return nil
}

// validateSnapshotCopyBeforeShip is the single shared schema-validation choke
// point for every path that can ship a schema-profiled SQLite snapshot copy:
//   - in-container fresh snapshots (Step B -> Step C in shipSnapshotArtifactLocked)
//   - in-container resumed/retried snapshots (Step A -> Step C in shipSnapshotArtifactLocked)
//   - broker crash-harvest raw copies (shipHarvestSnapshotLocked)
//
// It reads the exact [0, copySize) bytes from copyFile (without altering
// copyFile's offset or touching the live source file) into a private temp
// directory outside the agent home, unpacking "db" and optional "wal" members
// for SnapshotMethodRawCopyTar or copying the single SQLite file otherwise,
// and validates that copy against schemaProfile via ValidateSQLiteSchema.
func validateSnapshotCopyBeforeShip(
	ctx context.Context,
	copyFile *os.File,
	copySize int64,
	snapshotMethod string,
	schemaProfile string,
) error {
	if schemaProfile == "" {
		return nil
	}
	expected, ok := ExpectedSQLiteSchemaForProfile(schemaProfile)
	if !ok {
		return fmt.Errorf("%w: unknown schema profile %q", ErrSnapshotSchemaMismatch, schemaProfile)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if copyFile == nil || copySize <= 0 {
		return errors.New("shipper: empty snapshot copy for schema validation")
	}

	tmpDir, err := os.MkdirTemp("", "scion-snapshot-validate-*")
	if err != nil {
		return fmt.Errorf("create snapshot schema validation temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	dbPath := filepath.Join(tmpDir, "db")
	sr := io.NewSectionReader(copyFile, 0, copySize)

	switch snapshotMethod {
	case SnapshotMethodRawCopyTar:
		walPath := dbPath + "-wal"
		sawDB := false
		tr := tar.NewReader(sr)
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return fmt.Errorf("read raw-copy tar for schema validation: %w", err)
			}
			var dstPath string
			switch hdr.Name {
			case "db":
				dstPath = dbPath
				sawDB = true
			case "wal":
				dstPath = walPath
			default:
				return fmt.Errorf("unexpected raw-copy tar member %q", hdr.Name)
			}
			out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
			if err != nil {
				return fmt.Errorf("create raw-copy validation file %s: %w", hdr.Name, err)
			}
			if err := copyExactContext(ctx, out, tr, hdr.Size); err != nil {
				_ = out.Close()
				return fmt.Errorf("extract raw-copy member %s for schema validation: %w", hdr.Name, err)
			}
			if err := out.Close(); err != nil {
				return fmt.Errorf("close raw-copy validation file %s: %w", hdr.Name, err)
			}
		}
		if !sawDB {
			return errors.New("raw-copy tar missing db member")
		}
	default:
		out, err := os.OpenFile(dbPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err != nil {
			return fmt.Errorf("create snapshot validation file: %w", err)
		}
		if err := copyExactContext(ctx, out, sr, copySize); err != nil {
			_ = out.Close()
			return fmt.Errorf("copy snapshot for schema validation: %w", err)
		}
		if err := out.Close(); err != nil {
			return fmt.Errorf("close snapshot validation file: %w", err)
		}
	}

	return ValidateSQLiteSchema(ctx, dbPath, expected)
}
