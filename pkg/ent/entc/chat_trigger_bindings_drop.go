// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

package entc

import (
	"context"
	"fmt"

	"entgo.io/ent/dialect"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
)

// chatTriggerBindingsDropFloor is the minimum pkg/version.DowngradeFloor tag
// for dropping the retired chat_trigger_bindings table (ptone/scion#12066).
const chatTriggerBindingsDropFloor = "nightly-20261221"

// dropChatTriggerBindingsTable removes the retired chat_trigger_bindings table
// after schema migration (ptone/scion#12066 Phase 3 Rev 4). Drop-only,
// idempotent, and fail-closed: existing bindings are NOT auto-migrated into
// chat_trigger_project_sources.
func dropChatTriggerBindingsTable(ctx context.Context, client *ent.Client) error {
	driver := client.Driver()
	dial := driver.Dialect()
	switch dial {
	case dialect.SQLite, dialect.Postgres:
	default:
		return fmt.Errorf("drop retired chat_trigger_bindings table: unsupported dialect %q", dial)
	}
	tx, err := driver.Tx(ctx)
	if err != nil {
		return fmt.Errorf("begin chat_trigger_bindings table removal: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	exists, err := tableExistsInTx(ctx, tx, dial, "chat_trigger_bindings")
	if err != nil {
		return fmt.Errorf("probe chat_trigger_bindings table for drop: %w", err)
	}
	if !exists {
		logDestructiveMigrationOutcome(ctx, destructiveMigrationOutcome{
			name:           "drop_chat_trigger_bindings_table",
			downgradeFloor: chatTriggerBindingsDropFloor,
			dialect:        dial,
			objectKind:     "table",
		})
		return nil
	}
	if err := tx.Exec(ctx, "DROP TABLE IF EXISTS chat_trigger_bindings", []any{}, nil); err != nil {
		return fmt.Errorf("drop retired chat_trigger_bindings table: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit chat_trigger_bindings table removal: %w", err)
	}
	committed = true
	logDestructiveMigrationOutcome(ctx, destructiveMigrationOutcome{
		name:           "drop_chat_trigger_bindings_table",
		downgradeFloor: chatTriggerBindingsDropFloor,
		dialect:        dial,
		objectKind:     "table",
		dropped:        []string{"chat_trigger_bindings"},
	})
	return nil
}
