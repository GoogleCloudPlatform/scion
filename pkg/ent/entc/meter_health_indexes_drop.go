// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

package entc

import (
	"context"
	"fmt"

	"entgo.io/ent/dialect"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
)

// legacyMeterHealthTimestampIndexes are the three secondary indexes on
// meter_health's per-heartbeat timestamp columns (updated_at, last_receipt_at)
// removed so per-heartbeat liveness updates remain eligible for PostgreSQL HOT
// updates. AutoMigrate runs client.Schema.Create with migrate.WithDropIndex(false),
// so upgraded databases require explicit DROP INDEX IF EXISTS statements.
var legacyMeterHealthTimestampIndexes = []string{
	"meterhealth_final_state_updated_at",
	"meterhealth_updated_at",
	"meterhealth_last_receipt_at_agent_id",
}

// dropLegacyMeterHealthTimestampIndexes drops the retired timestamp indexes on
// meter_health and, on PostgreSQL, sets fillfactor = 80 on meter_health so
// heap pages reserve headroom for HOT updates on per-heartbeat liveness writes.
func dropLegacyMeterHealthTimestampIndexes(ctx context.Context, client *ent.Client) error {
	driver := client.Driver()
	dial := driver.Dialect()
	switch dial {
	case dialect.SQLite, dialect.Postgres:
	default:
		return fmt.Errorf("drop legacy meter_health timestamp indexes: unsupported dialect %q", dial)
	}
	tx, err := driver.Tx(ctx)
	if err != nil {
		return fmt.Errorf("begin legacy meter_health index removal: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	var toDrop []string
	for _, idx := range legacyMeterHealthTimestampIndexes {
		exists, err := indexExistsInTx(ctx, tx, dial, idx)
		if err != nil {
			return fmt.Errorf("probe legacy meter_health index %s: %w", idx, err)
		}
		if exists {
			toDrop = append(toDrop, idx)
		}
	}
	for _, idx := range toDrop {
		if err := tx.Exec(ctx, "DROP INDEX IF EXISTS "+idx, []any{}, nil); err != nil {
			return fmt.Errorf("drop legacy meter_health index %s: %w", idx, err)
		}
	}
	if dial == dialect.Postgres {
		if err := tx.Exec(ctx, "ALTER TABLE meter_health SET (fillfactor = 80)", []any{}, nil); err != nil {
			return fmt.Errorf("set meter_health fillfactor: %w", err)
		}
	}
	if len(toDrop) > 0 || dial == dialect.Postgres {
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit legacy meter_health index removal: %w", err)
		}
		committed = true
	}
	logDestructiveMigrationOutcome(ctx, destructiveMigrationOutcome{
		name:       "drop_legacy_meter_health_timestamp_indexes",
		dialect:    dial,
		objectKind: "index",
		dropped:    toDrop,
	})
	return nil
}
