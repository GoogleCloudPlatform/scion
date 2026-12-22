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

//go:build !no_sqlite

package servermigrate

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/migrate"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
)

// TestNonEntTableCoverage_SQLite implements design-10104.md §6.1 item 6:
// initializes a fresh in-memory SQLite database with Ent AutoMigrate,
// artifacts.Init, and webchat.Init, then asserts that every table in
// sqlite_master is classified (migrate.Tables, webchat_*, artifact*, or
// ignoredSourceTables), that the webchat and artifact counts match the
// expected snapshot (14 + 12), and that SQLite foreign keys sort
// artifact -> artifact_version -> artifact_file cleanly.
func TestNonEntTableCoverage_SQLite(t *testing.T) {
	ctx := context.Background()
	c, err := entc.OpenSQLite(":memory:", entc.PoolConfig{MaxOpenConns: 1})
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	defer func() { _ = c.Close() }()

	if err := entc.AutoMigrate(ctx, c); err != nil {
		t.Fatalf("entc.AutoMigrate: %v", err)
	}
	drv, ok := entc.SQLDriver(c.Driver())
	if !ok {
		t.Fatal("sqlite driver not sql")
	}
	db := drv.DB()

	if err := artifacts.NewStore(db, "sqlite").Init(ctx); err != nil {
		t.Fatalf("artifacts.Init: %v", err)
	}
	if err := hub.NewWebChatStore(db, "sqlite").Init(); err != nil {
		t.Fatalf("webchat.Init: %v", err)
	}

	entTables := make(map[string]bool, len(migrate.Tables))
	for _, mt := range migrate.Tables {
		entTables[mt.Name] = true
	}

	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`)
	if err != nil {
		t.Fatalf("list sqlite_master tables: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var webchatTables []string
	var artifactTables []string
	var unclassified []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan table name: %v", err)
		}
		switch {
		case entTables[name]:
			continue
		case strings.HasPrefix(name, "webchat_"):
			webchatTables = append(webchatTables, name)
		case strings.HasPrefix(name, "artifact"):
			artifactTables = append(artifactTables, name)
		case ignoredSourceTables[name] != "":
			continue
		default:
			unclassified = append(unclassified, name)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate sqlite_master: %v", err)
	}

	if len(unclassified) > 0 {
		t.Fatalf("unclassified non-Ent tables created by Init() (must be covered or listed in ignoredSourceTables): %v", unclassified)
	}

	const wantWebchatCount = 18
	const wantArtifactCount = 23
	if len(webchatTables) != wantWebchatCount {
		t.Errorf("webchat_* table count = %d, want %d; found: %v", len(webchatTables), wantWebchatCount, webchatTables)
	}
	if len(artifactTables) != wantArtifactCount {
		t.Errorf("artifact* table count = %d, want %d; found: %v", len(artifactTables), wantArtifactCount, artifactTables)
	}

	// Verify non-Ent FK ordering from SQLite PRAGMA foreign_key_list:
	// artifact -> artifact_version -> artifact_file.
	nonEnt := append(append([]string(nil), webchatTables...), artifactTables...)
	deps := make(map[string]map[string]struct{}, len(nonEnt))
	for _, tbl := range nonEnt {
		fkRows, err := db.QueryContext(ctx, fmt.Sprintf("PRAGMA foreign_key_list(%s)", quoteSQLiteIdent(tbl)))
		if err != nil {
			t.Fatalf("PRAGMA foreign_key_list(%s): %v", tbl, err)
		}
		for fkRows.Next() {
			var id, seq int
			var refTable, fromCol, toCol, onUpdate, onDelete, match string
			if err := fkRows.Scan(&id, &seq, &refTable, &fromCol, &toCol, &onUpdate, &onDelete, &match); err != nil {
				_ = fkRows.Close()
				t.Fatalf("scan foreign_key_list(%s): %v", tbl, err)
			}
			if deps[tbl] == nil {
				deps[tbl] = make(map[string]struct{})
			}
			deps[tbl][refTable] = struct{}{}
		}
		if err := fkRows.Err(); err != nil {
			_ = fkRows.Close()
			t.Fatalf("iterate foreign_key_list(%s): %v", tbl, err)
		}
		_ = fkRows.Close()
	}

	ordered, err := topoSort(nonEnt, deps)
	if err != nil {
		t.Fatalf("topoSort(non-Ent tables): %v", err)
	}
	pos := make(map[string]int, len(ordered))
	for i, n := range ordered {
		pos[n] = i
	}
	for child, parents := range deps {
		for parent := range parents {
			if pos[parent] >= pos[child] {
				t.Errorf("parent %q (pos %d) did not precede child %q (pos %d)", parent, pos[parent], child, pos[child])
			}
		}
	}
	if pos["artifact"] >= pos["artifact_version"] {
		t.Errorf("artifact (pos %d) must precede artifact_version (pos %d)", pos["artifact"], pos["artifact_version"])
	}
	if pos["artifact_version"] >= pos["artifact_file"] {
		t.Errorf("artifact_version (pos %d) must precede artifact_file (pos %d)", pos["artifact_version"], pos["artifact_file"])
	}
}

// TestLedgerSteps_SQLiteFreshInit exercises the SQLite half of design-10104.md
// §6.1 item 7: verifies fresh SQLite Init() populates webchat_migrations and
// artifact_migrations and that ledger currency rules accept deferrable steps
// and refuse unknown/missing steps.
func TestLedgerSteps_SQLiteFreshInit(t *testing.T) {
	ctx := context.Background()
	c, err := entc.OpenSQLite(":memory:", entc.PoolConfig{MaxOpenConns: 1})
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	defer func() { _ = c.Close() }()

	if err := entc.AutoMigrate(ctx, c); err != nil {
		t.Fatalf("entc.AutoMigrate: %v", err)
	}
	drv, ok := entc.SQLDriver(c.Driver())
	if !ok {
		t.Fatal("sqlite driver not sql")
	}
	db := drv.DB()

	if err := artifacts.NewStore(db, "sqlite").Init(ctx); err != nil {
		t.Fatalf("artifacts.Init: %v", err)
	}
	if err := hub.NewWebChatStore(db, "sqlite").Init(); err != nil {
		t.Fatalf("webchat.Init: %v", err)
	}

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin read tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	artSteps, err := readSQLiteLedgerSteps(ctx, tx, "artifact_migrations")
	if err != nil {
		t.Fatalf("readSQLiteLedgerSteps(artifact_migrations): %v", err)
	}
	if len(artSteps) == 0 {
		t.Fatal("expected non-empty artifact_migrations after Init()")
	}
	if !artSteps["0014_review_ladder"] {
		t.Errorf("expected 0014_review_ladder in fresh SQLite artifact_migrations; got %v", sortedKeys(artSteps))
	}
	if artSteps["0012_sponsor_backfill"] {
		t.Errorf("unexpected 0012_sponsor_backfill in fresh SQLite Init() artifact_migrations")
	}

	wcSteps, err := readSQLiteLedgerSteps(ctx, tx, "webchat_migrations")
	if err != nil {
		t.Fatalf("readSQLiteLedgerSteps(webchat_migrations): %v", err)
	}
	if len(wcSteps) == 0 {
		t.Fatal("expected non-empty webchat_migrations after Init()")
	}

	// Self-parity: fresh SQLite steps against their canonical Postgres target
	// equivalents must pass.
	if err := validateLedgerSteps("artifact_migrations", artSteps, canonicalLedgerSteps("artifact_migrations", artSteps)); err != nil {
		t.Errorf("artifact_migrations self-parity failed: %v", err)
	}
	if err := validateLedgerSteps("webchat_migrations", wcSteps, canonicalLedgerSteps("webchat_migrations", wcSteps)); err != nil {
		t.Errorf("webchat_migrations self-parity failed: %v", err)
	}

	// Fresh Init() must not write retired webchat steps.
	for retired := range retiredLedgerSteps["webchat_migrations"] {
		if wcSteps[retired] {
			t.Errorf("fresh SQLite webchat_migrations unexpectedly contains retired step %q", retired)
		}
	}

	// Close read-only tx before inserting pre-retirement rows into SQLite webchat_migrations.
	_ = tx.Rollback()

	for _, retired := range []string{"thread_id_backfill", "thread_id_index"} {
		if _, err := db.ExecContext(ctx, `INSERT INTO webchat_migrations (name, completed_at) VALUES (?, '2026-08-24T00:00:00Z')`, retired); err != nil {
			t.Fatalf("insert retired step %q: %v", retired, err)
		}
	}
	tx2, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin read tx2: %v", err)
	}
	defer func() { _ = tx2.Rollback() }()

	preRetSteps, err := readSQLiteLedgerSteps(ctx, tx2, "webchat_migrations")
	if err != nil {
		t.Fatalf("readSQLiteLedgerSteps(pre-retirement webchat_migrations): %v", err)
	}
	freshTarget := canonicalLedgerSteps("webchat_migrations", wcSteps)
	if err := validateLedgerSteps("webchat_migrations", preRetSteps, freshTarget); err != nil {
		t.Errorf("pre-retirement SQLite webchat_migrations should pass against fresh target: %v", err)
	}

	// An unknown step in the pre-retirement SQLite ledger must still fail.
	preRetWithUnknown := make(map[string]bool, len(preRetSteps)+1)
	for k, v := range preRetSteps {
		preRetWithUnknown[k] = v
	}
	preRetWithUnknown["9999_future_step"] = true
	if err := validateLedgerSteps("webchat_migrations", preRetWithUnknown, freshTarget); err == nil || !strings.Contains(err.Error(), "9999_future_step") {
		t.Errorf("expected unknown step alongside retired steps to fail, got: %v", err)
	}
}

// TestCheckSourceTables_AndIgnoreFlag verifies fail-closed source table
// classification and the --ignore-source-table operator escape hatch.
func TestCheckSourceTables_AndIgnoreFlag(t *testing.T) {
	ctx := context.Background()
	c, err := entc.OpenSQLite(":memory:", entc.PoolConfig{MaxOpenConns: 1})
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	defer func() { _ = c.Close() }()

	drv, ok := entc.SQLDriver(c.Driver())
	if !ok {
		t.Fatal("sqlite driver not sql")
	}
	db := drv.DB()

	for _, ddl := range []string{
		`CREATE TABLE users (id TEXT PRIMARY KEY)`,
		`CREATE TABLE legacy_orphan_table (id TEXT PRIMARY KEY)`,
		`CREATE TABLE another_orphan (id TEXT PRIMARY KEY)`,
	} {
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			t.Fatalf("exec %q: %v", ddl, err)
		}
	}

	plan := &Plan{
		Tables: []TablePlan{
			{Name: "users", Strategy: StrategyEntCopy},
		},
	}

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin read tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Without ignore list: must refuse and name both unclassified tables.
	err = checkSourceTables(ctx, tx, plan, nil)
	if err == nil {
		t.Fatal("expected error for unclassified source tables, got nil")
	}
	for _, want := range []string{"another_orphan", "legacy_orphan_table", "--ignore-source-table"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err.Error(), want)
		}
	}

	// Partial ignore list: still refuses the unacknowledged table.
	err = checkSourceTables(ctx, tx, plan, []string{"legacy_orphan_table"})
	if err == nil {
		t.Fatal("expected error when one unclassified table remains")
	}
	if !strings.Contains(err.Error(), "another_orphan") || strings.Contains(err.Error(), "legacy_orphan_table") {
		t.Errorf("unexpected partial-ignore error: %v", err)
	}

	// Full ignore list: succeeds.
	if err := checkSourceTables(ctx, tx, plan, []string{"legacy_orphan_table", "another_orphan"}); err != nil {
		t.Fatalf("expected success when all extra tables are ignored, got: %v", err)
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
