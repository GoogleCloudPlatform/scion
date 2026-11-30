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

package servermigrate

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/migrate"
)

// Strategy identifies how a table's rows are copied from SQLite to PostgreSQL.
type Strategy string

const (
	StrategyEntCopy Strategy = "ent"
	StrategyRawCopy Strategy = "raw"
)

// ColumnMeta describes a target PostgreSQL table column discovered via
// information_schema.columns.
type ColumnMeta struct {
	Name       string
	DataType   string
	IsNullable bool
	HasDefault bool
	Ordinal    int
}

// TablePlan describes a single table in the topologically ordered migration
// plan.
type TablePlan struct {
	Name           string
	Strategy       Strategy
	Entity         *ent.EntityTable // non-nil when Strategy == StrategyEntCopy
	Columns        []ColumnMeta     // populated when Strategy == StrategyRawCopy
	PKColumns      []string         // populated when Strategy == StrategyRawCopy
	Deps           []string         // FK-referenced tables within the plan
	IsLedger       bool
	ExcludedReason string
}

// Plan is the ordered list of all tables owned by the Hub database.
type Plan struct {
	Tables []TablePlan
}

// excludedTables lists Hub tables intentionally skipped during migration,
// mapped to a mandatory human-readable reason. Empty by default: migration
// matches Hub restart semantics.
var excludedTables = map[string]string{}

// targetOnlyTables lists tables that exist only on PostgreSQL targets and have
// no SQLite counterpart.
var targetOnlyTables = map[string]string{
	"scion_event_payloads": "Postgres-only LISTEN/NOTIFY payload offload, TTL-swept; no SQLite counterpart",
}

// ignoredSourceTables lists SQLite-internal or legacy source tables tolerated
// without copying.
var ignoredSourceTables = map[string]string{
	"sqlite_sequence": "SQLite AUTOINCREMENT bookkeeping",
	"sqlite_stat1":    "SQLite ANALYZE statistics",
}

// ledgerTables are schema-migration ledger tables initialized by non-Ent store
// Init() methods before migration begins.
var ledgerTables = map[string]bool{
	"webchat_migrations":  true,
	"artifact_migrations": true,
}

// phase1Tables is the temporary Phase 1 vertical-slice allow-list covering one
// representative table per copy family:
//   - EntCopy: users, groups (FK parent of group_child_groups),
//     hub_encryption_policy (exercises sequence reset)
//   - RawCopy M2M join: group_child_groups
//   - RawCopy webchat (timestamp conversion): webchat_thread
//   - RawCopy artifacts (FK ordering): artifact -> artifact_version
//
// Removed in Phases 2 and 3.
var phase1Tables = map[string]bool{
	"users":                 true,
	"groups":                true,
	"group_child_groups":    true,
	"hub_encryption_policy": true,
	"webchat_thread":        true,
	"artifact":              true,
	"artifact_version":      true,
}

// BuildPlan constructs the complete, topologically ordered migration plan from
// generated ent.EntityTables, migrate.Tables, and target PostgreSQL
// introspection. The target schema (Ent AutoMigrate + artifacts.Init +
// webchat.Init) must already be initialized.
func BuildPlan(ctx context.Context, dstDB *sql.DB) (*Plan, error) {
	entByTable := make(map[string]ent.EntityTable, len(ent.EntityTables))
	for _, et := range ent.EntityTables {
		entByTable[et.Table] = et
	}

	tables := make(map[string]*TablePlan, len(migrate.Tables)+32)
	deps := make(map[string]map[string]struct{}, len(migrate.Tables)+32)
	addDep := func(child, parent string) {
		if child == "" || parent == "" {
			return
		}
		if deps[child] == nil {
			deps[child] = make(map[string]struct{})
		}
		deps[child][parent] = struct{}{}
	}

	migrateSet := make(map[string]bool, len(migrate.Tables))
	for _, mt := range migrate.Tables {
		migrateSet[mt.Name] = true
		tp := &TablePlan{
			Name:           mt.Name,
			ExcludedReason: excludedTables[mt.Name],
		}
		if et, ok := entByTable[mt.Name]; ok {
			etCopy := et
			tp.Strategy = StrategyEntCopy
			tp.Entity = &etCopy
		} else {
			tp.Strategy = StrategyRawCopy
		}
		tables[mt.Name] = tp
		for _, fk := range mt.ForeignKeys {
			if fk.RefTable != nil {
				addDep(mt.Name, fk.RefTable.Name)
			}
		}
	}

	// Discover non-Ent tables from the target Postgres schema.
	targetTables, err := listTargetTables(ctx, dstDB)
	if err != nil {
		return nil, fmt.Errorf("listing target tables: %w", err)
	}
	for _, name := range targetTables {
		if migrateSet[name] {
			continue
		}
		if _, ok := targetOnlyTables[name]; ok {
			continue
		}
		tables[name] = &TablePlan{
			Name:           name,
			Strategy:       StrategyRawCopy,
			IsLedger:       ledgerTables[name],
			ExcludedReason: excludedTables[name],
		}
	}

	// Discover non-Ent foreign keys from pg_constraint.
	pgFKs, err := listTargetForeignKeys(ctx, dstDB)
	if err != nil {
		return nil, fmt.Errorf("listing target foreign keys: %w", err)
	}
	for _, fk := range pgFKs {
		if _, ok := tables[fk.child]; !ok {
			continue
		}
		if _, ok := tables[fk.parent]; !ok {
			continue
		}
		addDep(fk.child, fk.parent)
	}

	// Populate column metadata and validate supported types for RawCopy tables.
	for name, tp := range tables {
		if tp.Strategy != StrategyRawCopy || tp.ExcludedReason != "" {
			continue
		}
		cols, err := introspectTargetColumns(ctx, dstDB, name)
		if err != nil {
			return nil, fmt.Errorf("introspecting target columns for %s: %w", name, err)
		}
		for _, col := range cols {
			if !supportedRawDataType(col.DataType) {
				return nil, fmt.Errorf("unsupported target column type %q on %s.%s", col.DataType, name, col.Name)
			}
		}
		tp.Columns = cols
	}

	// Topological sort over all tables in the plan.
	tableNames := make([]string, 0, len(tables))
	for name := range tables {
		tableNames = append(tableNames, name)
	}
	ordered, err := topoSort(tableNames, deps)
	if err != nil {
		return nil, err
	}

	plan := &Plan{Tables: make([]TablePlan, 0, len(ordered))}
	for _, name := range ordered {
		tp := tables[name]
		if d := deps[name]; len(d) > 0 {
			tp.Deps = make([]string, 0, len(d))
			for p := range d {
				tp.Deps = append(tp.Deps, p)
			}
			sort.Strings(tp.Deps)
		}
		plan.Tables = append(plan.Tables, *tp)
	}
	return plan, nil
}

type fkEdge struct {
	child  string
	parent string
}

func listTargetTables(ctx context.Context, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT table_name
		FROM information_schema.tables
		WHERE table_schema = current_schema()
		  AND table_type = 'BASE TABLE'
		ORDER BY table_name
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

func listTargetForeignKeys(ctx context.Context, db *sql.DB) ([]fkEdge, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT c.conrelid::regclass::text AS child_table,
		       c.confrelid::regclass::text AS parent_table
		FROM pg_constraint c
		JOIN pg_namespace n ON n.oid = c.connamespace
		WHERE c.contype = 'f'
		  AND n.nspname = current_schema()
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var edges []fkEdge
	for rows.Next() {
		var child, parent string
		if err := rows.Scan(&child, &parent); err != nil {
			return nil, err
		}
		edges = append(edges, fkEdge{
			child:  unqualifyRegclass(child),
			parent: unqualifyRegclass(parent),
		})
	}
	return edges, rows.Err()
}

// unqualifyRegclass strips optional schema qualification and double quotes
// returned by PostgreSQL's regclass::text cast (e.g. `myschema."artifact"` -> `artifact`).
func unqualifyRegclass(s string) string {
	if idx := strings.LastIndexByte(s, '.'); idx >= 0 {
		s = s[idx+1:]
	}
	return strings.Trim(s, `"`)
}

// topoSort returns table names in deterministic topological order (parents
// before children) using Kahn's algorithm with alphabetical tie-breaking.
// Self-references or cycles fail with an error naming the involved tables.
func topoSort(names []string, deps map[string]map[string]struct{}) ([]string, error) {
	nodeSet := make(map[string]bool, len(names))
	for _, n := range names {
		nodeSet[n] = true
	}

	inDegree := make(map[string]int, len(names))
	children := make(map[string][]string, len(names))
	for _, n := range names {
		inDegree[n] = 0
	}

	for child, parents := range deps {
		if !nodeSet[child] {
			continue
		}
		for parent := range parents {
			if !nodeSet[parent] {
				continue
			}
			if parent == child {
				return nil, fmt.Errorf("foreign-key self-reference cycle on table %q", child)
			}
			inDegree[child]++
			children[parent] = append(children[parent], child)
		}
	}

	var ready []string
	for _, n := range names {
		if inDegree[n] == 0 {
			ready = append(ready, n)
		}
	}
	sort.Strings(ready)

	ordered := make([]string, 0, len(names))
	for len(ready) > 0 {
		cur := ready[0]
		ready = ready[1:]
		ordered = append(ordered, cur)

		nextChildren := children[cur]
		sort.Strings(nextChildren)
		for _, ch := range nextChildren {
			inDegree[ch]--
			if inDegree[ch] == 0 {
				ready = insertSorted(ready, ch)
			}
		}
	}

	if len(ordered) != len(names) {
		var stuck []string
		for _, n := range names {
			if inDegree[n] > 0 {
				stuck = append(stuck, n)
			}
		}
		sort.Strings(stuck)
		return nil, fmt.Errorf("foreign-key cycle involving tables: %s", strings.Join(stuck, ", "))
	}

	return ordered, nil
}

func insertSorted(s []string, v string) []string {
	i := sort.SearchStrings(s, v)
	s = append(s, "")
	copy(s[i+1:], s[i:])
	s[i] = v
	return s
}
