// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

package entc

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
)

// destructiveMigrationOutcome describes the result of a destructive startup
// migration step so each step emits one consistent structured INFO line at
// startup (ptone/scion#12531).
type destructiveMigrationOutcome struct {
	// name is the stable identifier for the migration step.
	name string
	// downgradeFloor is the nightly-YYYYMMDD pkg/version.DowngradeFloor tag
	// that introduced this destructive migration, if any.
	downgradeFloor string
	// dialect is the SQL dialect name (dialect.SQLite or dialect.Postgres).
	dialect string
	// objectKind is the singular noun for the retired schema object ("table",
	// "column", "index", or "object").
	objectKind string
	// dropped lists the names of retired objects actually dropped during this
	// startup. Empty means every target object was already absent (skipped).
	dropped []string
}

// logDestructiveMigrationOutcome emits one structured INFO log line describing
// whether a destructive startup migration dropped retired objects or skipped
// because they were already absent.
func logDestructiveMigrationOutcome(ctx context.Context, o destructiveMigrationOutcome) {
	outcome := "skipped"
	msg := "destructive startup migration: already absent, skipped"
	if len(o.dropped) > 0 {
		outcome = "dropped"
		noun := o.objectKind
		if noun == "" {
			noun = "object"
		}
		if len(o.dropped) != 1 {
			noun = pluralizeObjectKind(noun)
		}
		msg = fmt.Sprintf("destructive startup migration: dropped %d retired %s (%s)", len(o.dropped), noun, strings.Join(o.dropped, ", "))
	}
	attrs := []any{
		"migration", o.name,
		"outcome", outcome,
		"affected_count", len(o.dropped),
		"dialect", o.dialect,
	}
	if len(o.dropped) > 0 {
		attrs = append(attrs, "dropped", o.dropped)
	}
	if o.downgradeFloor != "" {
		attrs = append(attrs, "downgrade_floor", o.downgradeFloor)
	}
	slog.InfoContext(ctx, msg, attrs...)
}

func pluralizeObjectKind(kind string) string {
	switch kind {
	case "index":
		return "indexes"
	default:
		return kind + "s"
	}
}

// indexExistsInTx reports whether indexName exists in the active schema inside tx.
func indexExistsInTx(ctx context.Context, tx dialect.Tx, dial, indexName string) (bool, error) {
	var (
		query string
		args  []any
	)
	switch dial {
	case dialect.SQLite:
		query = "SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = ? LIMIT 1"
		args = []any{indexName}
	case dialect.Postgres:
		query = "SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = current_schema() AND c.relkind IN ('i', 'I') AND c.relname = $1 LIMIT 1"
		args = []any{indexName}
	default:
		return false, fmt.Errorf("unsupported dialect %q", dial)
	}
	var rows entsql.Rows
	if err := tx.Query(ctx, query, args, &rows); err != nil {
		return false, fmt.Errorf("probe index %s: %w", indexName, err)
	}
	found := rows.Next()
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, fmt.Errorf("probe index %s: %w", indexName, err)
	}
	if err := rows.Close(); err != nil {
		return false, fmt.Errorf("probe index %s: %w", indexName, err)
	}
	return found, nil
}
