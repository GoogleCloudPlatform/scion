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

// Package servermigrate orchestrates full Hub database migration from SQLite
// to PostgreSQL across Ent node tables, Ent M2M join tables, and non-Ent
// stores (webchat_* and artifact*).
package servermigrate

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"entgo.io/ent/dialect"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
)

// OperatorNotice is printed before the copy starts and repeated on success to
// remind operators that external secret backends, encryption keys, and artifact
// storage are not moved by server migrate (§7.5).
const OperatorNotice = "Secrets ciphertext, secret references and artifact metadata were copied. The PostgreSQL Hub must use the same secret backend, encryption keys and artifact storage as the source Hub."

// Options configures a servermigrate.Run execution.
type Options struct {
	// BatchSize is the maximum number of rows per bulk INSERT statement
	// (0 uses the default, clamped per table to stay within PostgreSQL's
	// 65,535 bind-parameter limit).
	BatchSize int

	// IgnoreSourceTables lists additional SQLite table names explicitly
	// acknowledged by the operator as non-migrated.
	IgnoreSourceTables []string

	// SourceRunningOK overrides the hub_instances liveness preflight when the
	// source Hub crashed without recording stopped_at.
	SourceRunningOK bool

	// Logf, if non-nil, receives human-readable progress lines (table names
	// and counts only; never row values).
	Logf func(format string, args ...any)

	// injectAfterTable, when non-empty (tests only), aborts the transaction
	// immediately after copying the named table to exercise rollback behavior.
	injectAfterTable string

	// currentVersion, when non-empty (tests only), overrides version.Short()
	// for the hub_instances newer-source version preflight.
	currentVersion string

	// nowFunc, when non-nil (tests only), overrides time.Now for the
	// hub_instances liveness preflight.
	nowFunc func() time.Time
}

// Run migrates Hub data from src (read-only SQLite) to dst (PostgreSQL).
//
// Preconditions:
//   - src is opened read-only via entc.OpenSQLiteReadOnly.
//   - dst has already run Ent AutoMigrate and relay role grants.
//
// Run initializes the non-Ent schemas on dst (artifacts and webchat), verifies
// that all non-ledger tables on dst are empty, copies data inside a single
// source read transaction and a single target write transaction, resets
// sequences, verifies per-table COUNT(*) equality, and commits. Any error
// rolls back the target transaction, leaving data tables empty.
func Run(ctx context.Context, src, dst *ent.Client, opts Options) (*Report, error) {
	logf := opts.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}

	srcDrv, ok := entc.SQLDriver(src.Driver())
	if !ok {
		return nil, fmt.Errorf("source client is not backed by a SQL driver")
	}
	dstDrv, ok := entc.SQLDriver(dst.Driver())
	if !ok {
		return nil, fmt.Errorf("destination client is not backed by a SQL driver")
	}
	srcDB := srcDrv.DB()
	dstDB := dstDrv.DB()

	// Initialize non-Ent target schemas before copying any Ent rows so store
	// Init() backfills run as no-ops against empty Ent tables.
	logf("Initializing destination artifact schema")
	if err := artifacts.NewStore(dstDB, "postgres").Init(ctx); err != nil {
		return nil, RedactError(fmt.Errorf("initializing destination artifact schema: %w", err))
	}
	logf("Initializing destination webchat schema")
	if err := hub.NewWebChatStore(dstDB, "postgres").Init(); err != nil {
		return nil, RedactError(fmt.Errorf("initializing destination webchat schema: %w", err))
	}

	plan, err := BuildPlan(ctx, dstDB)
	if err != nil {
		return nil, RedactError(fmt.Errorf("building migration plan: %w", err))
	}

	if err := checkTargetEmpty(ctx, dstDB, plan); err != nil {
		return nil, RedactError(err)
	}

	// Single read transaction on SQLite for a consistent snapshot.
	srcTx, err := srcDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, RedactError(fmt.Errorf("beginning source read transaction: %w", err))
	}
	defer func() { _ = srcTx.Rollback() }()

	if err := checkSourceTables(ctx, srcTx, plan, opts.IgnoreSourceTables); err != nil {
		return nil, RedactError(err)
	}

	if err := checkEntSourceSchema(ctx, srcTx, plan); err != nil {
		return nil, RedactError(err)
	}

	if err := checkLedgerCurrency(ctx, srcTx, dstDB, plan); err != nil {
		return nil, RedactError(err)
	}

	srcEntTx := entc.ClientOnTx(srcTx, dialect.SQLite)

	if err := checkSourceVersion(ctx, srcEntTx, opts.currentVersion, logf); err != nil {
		return nil, RedactError(err)
	}

	now := time.Now().UTC()
	if opts.nowFunc != nil {
		now = opts.nowFunc()
	}
	if err := checkSourceLiveness(ctx, srcEntTx, now, opts.SourceRunningOK); err != nil {
		return nil, RedactError(err)
	}

	// Single write transaction on PostgreSQL so any failure leaves the target empty.
	dstTx, err := dstDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, RedactError(fmt.Errorf("beginning target write transaction: %w", err))
	}
	defer func() { _ = dstTx.Rollback() }()

	if _, err := dstTx.ExecContext(ctx, "SET LOCAL statement_timeout = 0"); err != nil {
		return nil, RedactError(fmt.Errorf("disabling target statement_timeout: %w", err))
	}
	if _, err := dstTx.ExecContext(ctx, "SET LOCAL idle_in_transaction_session_timeout = 0"); err != nil {
		return nil, RedactError(fmt.Errorf("disabling target idle_in_transaction_session_timeout: %w", err))
	}

	dstEntTx := entc.ClientOnTx(dstTx, dialect.Postgres)

	report := &Report{
		Tables: make([]TableReport, 0, len(plan.Tables)),
	}
	type copiedEntry struct {
		reportIdx int
		table     string
		filtered  int
	}
	var copied []copiedEntry
	var copiedTables []string

	for _, tp := range plan.Tables {
		if tp.ExcludedReason != "" {
			report.Tables = append(report.Tables, TableReport{
				Table:    tp.Name,
				Strategy: tp.Strategy,
				Status:   StatusExcluded,
				Note:     tp.ExcludedReason,
			})
			continue
		}

		var tr TableReport
		tr.Table = tp.Name
		tr.Strategy = tp.Strategy

		switch tp.Strategy {
		case StrategyEntCopy:
			stats, err := copyEntTable(ctx, srcEntTx, dstEntTx, tp, opts.BatchSize, logf)
			if err != nil {
				return report, RedactError(fmt.Errorf("copying ent table %s: %w", tp.Name, err))
			}
			tr.Source = stats.Source
			tr.Filtered = stats.Filtered
			tr.Target = stats.Inserted
		case StrategyRawCopy:
			if tp.IsLedger {
				if err := clearTargetLedger(ctx, dstTx, tp.Name); err != nil {
					return report, RedactError(err)
				}
				tr.Note = "ledger"
			}
			n, err := copyRawTable(ctx, srcTx, dstTx, tp, opts.BatchSize)
			if err != nil {
				return report, RedactError(fmt.Errorf("copying raw table %s: %w", tp.Name, err))
			}
			tr.Source = n
			tr.Target = n
		default:
			return report, fmt.Errorf("unknown copy strategy %q for table %s", tp.Strategy, tp.Name)
		}

		idx := len(report.Tables)
		report.Tables = append(report.Tables, tr)
		copied = append(copied, copiedEntry{
			reportIdx: idx,
			table:     tp.Name,
			filtered:  tr.Filtered,
		})
		copiedTables = append(copiedTables, tp.Name)
		logf("copied %-32s strategy=%-3s rows=%d", tp.Name, tp.Strategy, tr.Target)

		if opts.injectAfterTable != "" && opts.injectAfterTable == tp.Name {
			return report, fmt.Errorf("injected test failure after table %s", tp.Name)
		}
	}

	// Reset sequences on copied tables inside the migration transaction.
	seqReports, err := resetSequences(ctx, dstTx, copiedTables)
	if err != nil {
		return report, RedactError(err)
	}
	report.Sequences = seqReports
	for _, s := range seqReports {
		logf("sequence %s.%s → %d", s.Table, s.Column, s.Value)
	}

	// Verify COUNT(*) on both sides inside the transactions before COMMIT.
	var mismatches []string
	for _, ce := range copied {
		srcCount, err := countTableSQLite(ctx, srcTx, ce.table)
		if err != nil {
			return report, RedactError(err)
		}
		dstCount, err := countTablePostgres(ctx, dstTx, ce.table)
		if err != nil {
			return report, RedactError(err)
		}
		tr := &report.Tables[ce.reportIdx]
		tr.Source = srcCount
		tr.Target = dstCount
		want := srcCount - ce.filtered
		if dstCount != want {
			tr.Status = StatusMismatch
			mismatches = append(mismatches, fmt.Sprintf("%s (source=%d filtered=%d target=%d)", ce.table, srcCount, ce.filtered, dstCount))
		} else {
			tr.Status = StatusOK
		}
	}
	if len(mismatches) > 0 {
		return report, fmt.Errorf("row count verification failed: %s", strings.Join(mismatches, "; "))
	}

	if err := dstTx.Commit(); err != nil {
		return report, RedactError(fmt.Errorf("committing migration transaction: %w", err))
	}
	report.Committed = true
	return report, nil
}
