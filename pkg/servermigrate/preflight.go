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
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/hubinstance"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
	"github.com/GoogleCloudPlatform/scion/pkg/version/update"
)

var errSourceTableMissing = errors.New("does not exist or has no columns")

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

// checkEntSourceSchema compares SQLite PRAGMA table_info against
// EntityTable.Columns for every non-excluded Ent table in plan (§4.6).
// A missing table or column refuses the run; extra legacy columns on SQLite
// are ignored (AutoMigrate uses WithDropColumn(false)).
func checkEntSourceSchema(ctx context.Context, srcTx *sql.Tx, plan *Plan) error {
	var missingTables []string
	var missingCols []string

	for _, tp := range plan.Tables {
		if tp.Strategy != StrategyEntCopy || tp.ExcludedReason != "" || tp.Entity == nil {
			continue
		}
		srcCols, _, err := introspectSourceColumns(ctx, srcTx, tp.Name)
		if errors.Is(err, errSourceTableMissing) {
			missingTables = append(missingTables, tp.Name)
			continue
		}
		if err != nil {
			return fmt.Errorf("introspecting source Ent table %s: %w", tp.Name, err)
		}
		for _, col := range tp.Entity.Columns {
			if _, ok := srcCols[col]; !ok {
				missingCols = append(missingCols, tp.Name+"."+col)
			}
		}
	}

	if len(missingTables) > 0 || len(missingCols) > 0 {
		sort.Strings(missingTables)
		sort.Strings(missingCols)
		var parts []string
		if len(missingTables) > 0 {
			parts = append(parts, "missing tables: "+strings.Join(missingTables, ", "))
		}
		if len(missingCols) > 0 {
			parts = append(parts, "missing columns: "+strings.Join(missingCols, ", "))
		}
		return fmt.Errorf(
			"source database Ent schema is too old (%s); start the Hub once on this SQLite database with this scion version, stop it, then re-run server migrate",
			strings.Join(parts, "; "),
		)
	}
	return nil
}

// checkSourceVersion inspects hub_instances.version on the source database and
// refuses if any recorded Hub version compares strictly newer than the running
// scion binary (§4.6). Unparseable/dev versions log a warning instead of
// refusing.
func checkSourceVersion(ctx context.Context, srcEntTx *ent.Client, currentVer string, logf func(string, ...any)) error {
	if currentVer == "" {
		currentVer = version.Short()
	}
	rows, err := srcEntTx.HubInstance.Query().All(ctx)
	if err != nil {
		return fmt.Errorf("reading source hub_instances for version check: %w", err)
	}

	warnedCurrent := false
	for _, row := range rows {
		if row.Version == "" {
			continue
		}
		cls := update.Compare(currentVer, row.Version)
		switch cls {
		case update.ClassUpgrade, update.ClassSwitchNewer:
			return fmt.Errorf(
				"source database was used by a newer scion version (%s > current %s); run server migrate with a binary at least as new as the source Hub",
				row.Version, currentVer,
			)
		case update.ClassUnknown:
			if logf != nil {
				if !update.IsReleaseTag(currentVer) {
					if !warnedCurrent {
						logf("WARNING: cannot compare source hub_instances version %q against non-release build %q; continuing", row.Version, currentVer)
						warnedCurrent = true
					}
				} else {
					logf("WARNING: cannot compare non-release source hub_instances version %q against current %q; continuing", row.Version, currentVer)
				}
			}
		}
	}
	return nil
}

// checkSourceLiveness refuses to migrate from a SQLite database whose
// hub_instances table shows a live Hub heartbeat (stopped_at IS NULL and
// last_seen within hub.HubInstanceStaleAfter), unless sourceRunningOK is true
// (§7.3).
func checkSourceLiveness(ctx context.Context, srcEntTx *ent.Client, now time.Time, sourceRunningOK bool) error {
	if sourceRunningOK {
		return nil
	}
	rows, err := srcEntTx.HubInstance.Query().
		Where(hubinstance.StoppedAtIsNil()).
		All(ctx)
	if err != nil {
		return fmt.Errorf("checking source hub_instances liveness: %w", err)
	}
	for _, row := range rows {
		age := now.Sub(row.LastSeen)
		if age <= hub.HubInstanceStaleAfter {
			label := row.Label
			if label == "" {
				label = row.ID
			}
			if age < 0 {
				age = 0
			}
			return fmt.Errorf(
				"source Hub appears to be running (instance %s, last seen %s ago); stop it first (or pass --source-running-ok to override)",
				label, age.Truncate(time.Second),
			)
		}
	}
	return nil
}
