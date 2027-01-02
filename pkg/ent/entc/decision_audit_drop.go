// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

package entc

import (
	"context"
	"fmt"

	"entgo.io/ent/dialect"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
)

// decisionAuditDropFloor is the minimum pkg/version.DowngradeFloor tag for
// dropping the retired decision_audits table (v0.3.0).
const decisionAuditDropFloor = "nightly-20261009"

// dropDecisionAuditTable removes retired persistence after schema migration.
// The table's absence is the idempotency marker; no other table is modified.
func dropDecisionAuditTable(ctx context.Context, client *ent.Client) error {
	driver := client.Driver()
	dial := driver.Dialect()
	switch dial {
	case dialect.SQLite, dialect.Postgres:
	default:
		return fmt.Errorf("drop retired decision audit table: unsupported dialect %q", dial)
	}
	tx, err := driver.Tx(ctx)
	if err != nil {
		return fmt.Errorf("begin decision audit table removal: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	exists, err := tableExistsInTx(ctx, tx, dial, "decision_audits")
	if err != nil {
		return fmt.Errorf("probe decision audit table for drop: %w", err)
	}
	if !exists {
		logDestructiveMigrationOutcome(ctx, destructiveMigrationOutcome{
			name:           "drop_decision_audits_table",
			downgradeFloor: decisionAuditDropFloor,
			dialect:        dial,
			objectKind:     "table",
		})
		return nil
	}
	if err := tx.Exec(ctx, "DROP TABLE IF EXISTS decision_audits", []any{}, nil); err != nil {
		return fmt.Errorf("drop retired decision audit table: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit decision audit table removal: %w", err)
	}
	committed = true
	logDestructiveMigrationOutcome(ctx, destructiveMigrationOutcome{
		name:           "drop_decision_audits_table",
		downgradeFloor: decisionAuditDropFloor,
		dialect:        dial,
		objectKind:     "table",
		dropped:        []string{"decision_audits"},
	})
	return nil
}
