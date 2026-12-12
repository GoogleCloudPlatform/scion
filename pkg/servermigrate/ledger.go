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

// deferrableLedgerSteps lists optional or deferrable data-migration ledger
// steps per ledger table that are permitted to differ between the source
// snapshot and a freshly Init()-ed target:
//   - artifact_migrations:
//   - 0012_sponsor_backfill is recorded only by BackfillSponsors (not Init()),
//     so a source may contain it while a fresh target does not.
//   - 0014_review_ladder may defer during Init(), so a source may omit it
//     while a fresh target contains it.
//   - webchat_migrations: none today.
var deferrableLedgerSteps = map[string]map[string]bool{
	"artifact_migrations": {
		"0012_sponsor_backfill": true,
		"0014_review_ladder":    true,
	},
	"webchat_migrations": {},
}

// retiredLedgerSteps lists historical ledger steps that were written by older
// scion versions and later removed from store Init(). Existing SQLite
// databases in the wild still carry these rows, whereas a freshly Init()-ed
// PostgreSQL target never writes them. Validation permits them in the source
// ledger (S \ T) without weakening the missing-from-source check (T \ S) or
// allowing unknown newer-binary steps.
var retiredLedgerSteps = map[string]map[string]bool{
	"webchat_migrations": {
		// Retired in #6342 (c2f59077d) when messages.thread_id writes stopped.
		"thread_id_backfill": true,
		// Retired in #6540 (7d1a91e2c) when messages.thread_id and its index were dropped.
		"thread_id_index": true,
	},
}

// ledgerStepAliases maps historical SQLite ledger step names to their
// equivalent PostgreSQL ledger step names where the two store Init()
// implementations diverged in naming for the same migration. Existing SQLite
// databases in the wild already hold the SQLite names, so currency validation
// canonicalizes them before comparing against the Postgres target ledger.
var ledgerStepAliases = map[string]map[string]string{
	"webchat_migrations": {
		"add_user_prefs_thread_columns":            "user_prefs_thread_columns",
		"add_user_prefs_thread_groups_migrated_at": "user_prefs_thread_groups_migrated_at",
	},
}

func canonicalLedgerSteps(table string, steps map[string]bool) map[string]bool {
	aliases := ledgerStepAliases[table]
	out := make(map[string]bool, len(steps))
	for step := range steps {
		if canon, ok := aliases[step]; ok {
			out[canon] = true
		} else {
			out[step] = true
		}
	}
	return out
}

// checkLedgerCurrency verifies that every non-excluded ledger table in plan
// satisfies the §4.6 source-schema currency rules:
//   - Any step present in source (S) that is neither in target (T) nor in the
//     known deferrable or retired step allow-lists refuses the run (source was
//     migrated by a newer scion).
//   - Any non-deferrable step present in target (T) that is missing from
//     source (S) refuses the run (source schema is too old).
func checkLedgerCurrency(ctx context.Context, srcTx *sql.Tx, dstDB *sql.DB, plan *Plan) error {
	for _, tp := range plan.Tables {
		if !tp.IsLedger || tp.ExcludedReason != "" {
			continue
		}
		srcSteps, err := readSQLiteLedgerSteps(ctx, srcTx, tp.Name)
		if err != nil {
			return fmt.Errorf("reading source ledger %s: %w", tp.Name, err)
		}
		dstSteps, err := readPostgresLedgerSteps(ctx, dstDB, tp.Name)
		if err != nil {
			return fmt.Errorf("reading target ledger %s: %w", tp.Name, err)
		}
		if err := validateLedgerSteps(tp.Name, srcSteps, dstSteps); err != nil {
			return err
		}
	}
	return nil
}

// validateLedgerSteps enforces §4.6 ledger currency rules for a single ledger
// table given the source step set S and target step set T.
func validateLedgerSteps(table string, srcSteps, dstSteps map[string]bool) error {
	deferrable := deferrableLedgerSteps[table]
	retired := retiredLedgerSteps[table]
	canonSrc := canonicalLedgerSteps(table, srcSteps)

	var unknownInSource []string
	for step := range canonSrc {
		if !dstSteps[step] && !deferrable[step] && !retired[step] {
			unknownInSource = append(unknownInSource, step)
		}
	}
	if len(unknownInSource) > 0 {
		sort.Strings(unknownInSource)
		return fmt.Errorf(
			"source database was last migrated by a newer scion (%s has unknown steps: %s); run server migrate with a binary at least as new as the source Hub",
			table, strings.Join(unknownInSource, ", "),
		)
	}

	var missingFromSource []string
	for step := range dstSteps {
		if !canonSrc[step] && !deferrable[step] {
			missingFromSource = append(missingFromSource, step)
		}
	}
	if len(missingFromSource) > 0 {
		sort.Strings(missingFromSource)
		return fmt.Errorf(
			"source database schema is too old (%s is missing required steps: %s); start the Hub once on this SQLite database with this scion version, stop it, then re-run server migrate",
			table, strings.Join(missingFromSource, ", "),
		)
	}

	return nil
}

func readSQLiteLedgerSteps(ctx context.Context, srcTx *sql.Tx, table string) (map[string]bool, error) {
	q := fmt.Sprintf("SELECT name FROM %s", quoteSQLiteIdent(table))
	rows, err := srcTx.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	steps := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		steps[name] = true
	}
	return steps, rows.Err()
}

func readPostgresLedgerSteps(ctx context.Context, dstDB *sql.DB, table string) (map[string]bool, error) {
	q := fmt.Sprintf("SELECT name FROM %s", pgx.Identifier{table}.Sanitize())
	rows, err := dstDB.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	steps := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		steps[name] = true
	}
	return steps, rows.Err()
}

// clearTargetLedger deletes all rows pre-populated by store Init() in a ledger
// table inside the migration transaction so the source's ledger can be copied
// verbatim.
func clearTargetLedger(ctx context.Context, dstTx *sql.Tx, table string) error {
	q := fmt.Sprintf("DELETE FROM %s", pgx.Identifier{table}.Sanitize())
	if _, err := dstTx.ExecContext(ctx, q); err != nil {
		return fmt.Errorf("clearing target ledger %s: %w", table, err)
	}
	return nil
}
