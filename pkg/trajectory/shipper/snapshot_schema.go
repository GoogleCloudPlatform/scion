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
	"context"
	"database/sql"
	"errors"
	"fmt"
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
// tables and columns match expected exactly. Any extra or missing table, or any
// extra or missing column, returns an error wrapping ErrSnapshotSchemaMismatch.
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

	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name ASC`)
	if err != nil {
		return fmt.Errorf("query sqlite_master: %w", err)
	}
	actualTables := make(map[string]struct{})
	var tableNames []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan table name: %w", err)
		}
		actualTables[name] = struct{}{}
		tableNames = append(tableNames, name)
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
