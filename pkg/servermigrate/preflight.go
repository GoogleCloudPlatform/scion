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

	"github.com/jackc/pgx/v5"
)

// checkTargetEmpty verifies that every non-ledger table in plan has zero rows
// on the target PostgreSQL database before any data is copied.
func checkTargetEmpty(ctx context.Context, dstDB *sql.DB, plan *Plan) error {
	var nonEmpty []string
	for _, tp := range plan.Tables {
		if tp.IsLedger {
			continue
		}
		var count int
		q := fmt.Sprintf("SELECT COUNT(*) FROM %s", pgx.Identifier{tp.Name}.Sanitize())
		if err := dstDB.QueryRowContext(ctx, q).Scan(&count); err != nil {
			return fmt.Errorf("counting target table %s: %w", tp.Name, err)
		}
		if count > 0 {
			nonEmpty = append(nonEmpty, fmt.Sprintf("%s: %d", tp.Name, count))
		}
	}
	if len(nonEmpty) > 0 {
		sort.Strings(nonEmpty)
		return fmt.Errorf("target database already contains Hub data (%s); server migrate only copies into an empty database", strings.Join(nonEmpty, ", "))
	}
	return nil
}

// checkSourceTables classifies every table present in the source SQLite
// database and fails closed if any table is neither in plan nor in the ignored
// source table sets.
func checkSourceTables(ctx context.Context, srcTx *sql.Tx, plan *Plan, extraIgnored []string) error {
	inPlan := make(map[string]bool, len(plan.Tables))
	for _, tp := range plan.Tables {
		inPlan[tp.Name] = true
	}
	extra := make(map[string]bool, len(extraIgnored))
	for _, name := range extraIgnored {
		if name != "" {
			extra[name] = true
		}
	}

	rows, err := srcTx.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`)
	if err != nil {
		return fmt.Errorf("listing source sqlite tables: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var unknown []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return fmt.Errorf("scanning source sqlite table name: %w", err)
		}
		if inPlan[name] {
			continue
		}
		if _, ok := ignoredSourceTables[name]; ok {
			continue
		}
		if extra[name] {
			continue
		}
		unknown = append(unknown, name)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating source sqlite tables: %w", err)
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Errorf("source database contains unclassified tables (%s); pass --ignore-source-table to acknowledge or upgrade scion", strings.Join(unknown, ", "))
	}
	return nil
}
