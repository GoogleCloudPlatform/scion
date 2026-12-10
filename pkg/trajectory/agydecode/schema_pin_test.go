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

package agydecode

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// pinnedAgySchema pins the expected tables and columns of an Antigravity
// conversation database (~/.gemini/antigravity-cli/conversations/*.db) matching
// the verified schema in createAgySchemaDB (fixture_test.go). Updating the
// fixture schema for a new agy release with additional tables or columns must
// be reviewed here alongside the decoder and shipper rules.
var pinnedAgySchema = map[string]map[string]struct{}{
	"trajectory_meta": {
		"trajectory_id":   {},
		"cascade_id":      {},
		"trajectory_type": {},
		"source":          {},
	},
	"steps": {
		"idx":               {},
		"step_type":         {},
		"status":            {},
		"has_subtrajectory": {},
		"metadata":          {},
	},
	"gen_metadata": {
		"idx":  {},
		"data": {},
		"size": {},
	},
	"trajectory_metadata_blob": {
		"id":   {},
		"data": {},
	},
}

func checkPinnedAgySchema(dbPath string, pinned map[string]map[string]struct{}) error {
	dsn, err := buildReadOnlyDSN(dbPath, defaultBusyTimeoutMs)
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open db %s: %w", dbPath, err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)

	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name ASC`)
	if err != nil {
		return fmt.Errorf("query sqlite_master: %w", err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan table name: %w", err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate sqlite_master: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close sqlite_master rows: %w", err)
	}

	for _, tbl := range tables {
		allowedCols, ok := pinned[tbl]
		if !ok {
			return fmt.Errorf("unexpected table %q outside pinned antigravity schema", tbl)
		}
		quoted := `"` + strings.ReplaceAll(tbl, `"`, `""`) + `"`
		colRows, err := db.Query("PRAGMA table_xinfo(" + quoted + ")")
		if err != nil {
			return fmt.Errorf("inspect columns for table %q: %w", tbl, err)
		}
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
			if _, ok := allowedCols[colName]; !ok {
				_ = colRows.Close()
				return fmt.Errorf("unexpected column %q on table %q outside pinned antigravity schema", colName, tbl)
			}
		}
		if err := colRows.Err(); err != nil {
			_ = colRows.Close()
			return fmt.Errorf("iterate table_xinfo for %q: %w", tbl, err)
		}
		if err := colRows.Close(); err != nil {
			return fmt.Errorf("close table_xinfo for %q: %w", tbl, err)
		}
	}
	return nil
}

func TestAntigravitySchemaPin(t *testing.T) {
	t.Run("pinned_fixture_matches", func(t *testing.T) {
		dbPath := buildMultiCallFixtureDB(t)
		if err := checkPinnedAgySchema(dbPath, pinnedAgySchema); err != nil {
			t.Fatalf("antigravity fixture schema drifted from pinned schema: %v", err)
		}
	})

	t.Run("rejects_extra_table", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "extra-table.db")
		db := createAgySchemaDB(t, dbPath)
		if _, err := db.Exec(`CREATE TABLE unexpected_table (id INTEGER PRIMARY KEY, val TEXT)`); err != nil {
			_ = db.Close()
			t.Fatalf("create extra table: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("close db: %v", err)
		}
		err := checkPinnedAgySchema(dbPath, pinnedAgySchema)
		if err == nil {
			t.Fatal("expected error for extra table outside pinned schema, got nil")
		}
		if !strings.Contains(err.Error(), "unexpected_table") {
			t.Fatalf("error %q did not name unexpected_table", err.Error())
		}
	})

	t.Run("rejects_extra_column", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "extra-column.db")
		db := createAgySchemaDB(t, dbPath)
		if _, err := db.Exec(`ALTER TABLE steps ADD COLUMN extra_col TEXT`); err != nil {
			_ = db.Close()
			t.Fatalf("add extra column: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("close db: %v", err)
		}
		err := checkPinnedAgySchema(dbPath, pinnedAgySchema)
		if err == nil {
			t.Fatal("expected error for extra column outside pinned schema, got nil")
		}
		if !strings.Contains(err.Error(), "steps") || !strings.Contains(err.Error(), "extra_col") {
			t.Fatalf("error %q did not name table and extra_col", err.Error())
		}
	})
}
