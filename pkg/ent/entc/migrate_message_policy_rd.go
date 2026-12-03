// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

package entc

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	mpMigrationActorKind      = "system"
	mpMigrationActorID        = "hub:startup_migration"
	mpLegacyDeleteChunkSize   = 500
	mpRetiredReasonChainDis   = "chain_disabled"
	pgNotNullViolation        = "23502"
	sqliteConstraintNotNull   = 1299
	mpConcurrentRaceErrPrefix = "concurrent legacy write detected; no schema change was committed. Restart the hub (it cleans up on the next start); a snapshot restore is not needed even if rollback guidance suggests one"
)

// Test-only hooks for deterministic fault injection, crash-between-steps, and
// concurrent-write race tests. All nil in production.
var (
	mpRDHooksMu                         sync.RWMutex
	beforeMPLegacyDeleteCommitHook      func(ctx context.Context) error
	afterMPLegacyDeleteBeforeCreateHook func(ctx context.Context) error
	afterMPSchemaCreateBeforeDropHook   func(ctx context.Context) error
	afterMPDropBeforeStripHook          func(ctx context.Context) error
	beforeMPStripCommitHook             func(ctx context.Context) error
)

// SetMessagePolicyRDMigrationHooksForTest sets optional test-only hooks for
// R-D migration fault injection and race testing. Pass nil functions to clear.
func SetMessagePolicyRDMigrationHooksForTest(
	beforeDeleteCommit func(ctx context.Context) error,
	afterDeleteBeforeCreate func(ctx context.Context) error,
	afterCreateBeforeDrop func(ctx context.Context) error,
	afterDropBeforeStrip func(ctx context.Context) error,
	beforeStripCommit func(ctx context.Context) error,
) {
	mpRDHooksMu.Lock()
	defer mpRDHooksMu.Unlock()
	beforeMPLegacyDeleteCommitHook = beforeDeleteCommit
	afterMPLegacyDeleteBeforeCreateHook = afterDeleteBeforeCreate
	afterMPSchemaCreateBeforeDropHook = afterCreateBeforeDrop
	afterMPDropBeforeStripHook = afterDropBeforeStrip
	beforeMPStripCommitHook = beforeStripCommit
}

func runMPRDHook(ctx context.Context, get func() func(context.Context) error) error {
	mpRDHooksMu.RLock()
	fn := get()
	mpRDHooksMu.RUnlock()
	if fn != nil {
		return fn(ctx)
	}
	return nil
}

// DeleteLegacyMessagePoliciesBeforeSchemaCreateForTest exposes step 2 of the
// R-D migration for cross-package integration tests (e.g. Postgres spy/probe
// fault injection in pkg/store/entadapter).
func DeleteLegacyMessagePoliciesBeforeSchemaCreateForTest(ctx context.Context, client *ent.Client) error {
	return deleteLegacyMessagePoliciesBeforeSchemaCreate(ctx, client)
}

type legacyPolicyRowMeta struct {
	ID        string `json:"policy_id"`
	ProjectID string `json:"project_id"`
	Name      string `json:"name"`
	Mode      string `json:"mode"`
	Enabled   bool   `json:"enabled"`
}

// deleteLegacyMessagePoliciesBeforeSchemaCreate runs inside AutoMigrate
// immediately before client.Schema.Create so that tightening
// message_policies.chain to NOT NULL and dropping legacy columns succeeds
// cleanly on databases that still hold pre-R-C legacy rows (including
// v0.4.0-preview.3/.4 schemas without a chain column).
//
// Invariants:
//   - All catalog probes run inside the delete transaction; any probe error is
//     fatal and never treated as "absent".
//   - Uses an explicit raw SQL column list (id, project_id, name, mode, enabled)
//     so it works against preview.3/.4 schemas lacking chain/revision.
//   - Pre-chain delete-all requires positive evidence: chain absent AND
//     violation_rule present; any other shape returns an error.
//   - Always SELECTs ids first (FOR UPDATE on Postgres), deletes strictly by
//     that id list (no blanket DELETE), writes one content-free
//     message_policy.legacy_deleted audit per deleted row into mutation_audits
//     using preview.3-compatible columns, and asserts
//     deleted == len(ids) == auditsWritten before commit.
//   - If legacy rows exist and mutation_audits is absent, returns an error and
//     rolls back — never deletes unaudited.
//   - When zero legacy rows exist, performs zero writes.
func deleteLegacyMessagePoliciesBeforeSchemaCreate(ctx context.Context, client *ent.Client) error {
	driver := client.Driver()
	dial := driver.Dialect()
	switch dial {
	case dialect.SQLite, dialect.Postgres:
	default:
		return fmt.Errorf("delete legacy message policies: unsupported dialect %q", dial)
	}

	tx, err := driver.Tx(ctx)
	if err != nil {
		return fmt.Errorf("begin legacy message policy cleanup: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	cols, exists, err := messagePolicyColumnsInTx(ctx, tx, dial)
	if err != nil {
		return fmt.Errorf("probe message_policies schema: %w", err)
	}
	if !exists {
		return nil
	}

	hasChain := cols["chain"]
	hasViolationRule := cols["violation_rule"]
	if !hasChain && !hasViolationRule {
		return fmt.Errorf("delete legacy message policies: unexpected message_policies schema (missing both chain and violation_rule)")
	}

	var selectSQL string
	if hasChain {
		selectSQL = "SELECT id, project_id, name, mode, enabled FROM message_policies WHERE chain IS NULL ORDER BY name ASC, id ASC"
	} else {
		// Positive evidence: chain is absent AND violation_rule is present (preview.3/.4).
		selectSQL = "SELECT id, project_id, name, mode, enabled FROM message_policies ORDER BY name ASC, id ASC"
	}
	if dial == dialect.Postgres {
		selectSQL += " FOR UPDATE"
	}

	var rows entsql.Rows
	if err := tx.Query(ctx, selectSQL, []any{}, &rows); err != nil {
		return fmt.Errorf("select legacy message policies: %w", err)
	}
	var legacy []legacyPolicyRowMeta
	for rows.Next() {
		var r legacyPolicyRowMeta
		if err := rows.Scan(&r.ID, &r.ProjectID, &r.Name, &r.Mode, &r.Enabled); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan legacy message policy: %w", err)
		}
		legacy = append(legacy, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate legacy message policies: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close legacy message policy rows: %w", err)
	}

	if len(legacy) == 0 {
		return nil
	}

	// Mandatory audit invariant: mutation_audits has existed since v0.4.0-preview.3.
	// If legacy rows exist and mutation_audits is absent, fail closed (never delete unaudited).
	auditExists, err := tableExistsInTx(ctx, tx, dial, "mutation_audits")
	if err != nil {
		return fmt.Errorf("probe mutation_audits table: %w", err)
	}
	if !auditExists {
		return fmt.Errorf("delete legacy message policies: mutation_audits table is missing; refusing unaudited deletion of %d legacy row(s)", len(legacy))
	}

	// Delete strictly by the selected id list (chunked; no blanket DELETE).
	var deletedTotal int64
	for start := 0; start < len(legacy); start += mpLegacyDeleteChunkSize {
		end := min(len(legacy), start+mpLegacyDeleteChunkSize)
		chunk := legacy[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, item := range chunk {
			placeholders[i] = sqlPlaceholder(dial, i+1)
			args[i] = item.ID
		}
		delSQL := "DELETE FROM message_policies WHERE id IN (" + strings.Join(placeholders, ", ") + ")"
		if hasChain {
			delSQL += " AND chain IS NULL"
		}
		var res sql.Result
		if err := tx.Exec(ctx, delSQL, args, &res); err != nil {
			return fmt.Errorf("delete legacy message policies: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("count deleted legacy message policies: %w", err)
		}
		deletedTotal += n
	}
	if deletedTotal != int64(len(legacy)) {
		return fmt.Errorf("delete legacy message policies: expected %d rows deleted, got %d", len(legacy), deletedTotal)
	}

	// Write one content-free MutationAudit per deleted row using columns present
	// in v0.4.0-preview.3's mutation_audits schema (compatible before Schema.Create).
	insertAuditSQL := fmt.Sprintf(
		"INSERT INTO mutation_audits (id, timestamp, mutation_type, actor_principal_kind, actor_principal_id, target_type, target_id, before_summary) VALUES (%s, %s, %s, %s, %s, %s, %s, %s)",
		sqlPlaceholder(dial, 1),
		sqlPlaceholder(dial, 2),
		sqlPlaceholder(dial, 3),
		sqlPlaceholder(dial, 4),
		sqlPlaceholder(dial, 5),
		sqlPlaceholder(dial, 6),
		sqlPlaceholder(dial, 7),
		sqlPlaceholder(dial, 8),
	)
	now := time.Now().UTC()
	auditsWritten := 0
	for _, item := range legacy {
		summary, err := json.Marshal(item)
		if err != nil {
			return fmt.Errorf("marshal legacy policy deletion audit summary: %w", err)
		}
		var auditID any = uuid.New()
		if dial == dialect.SQLite {
			auditID = auditID.(uuid.UUID).String()
		}
		var res sql.Result
		if err := tx.Exec(
			ctx,
			insertAuditSQL,
			[]any{
				auditID,
				now,
				store.MutationTypeMessagePolicyLegacyDeleted,
				mpMigrationActorKind,
				mpMigrationActorID,
				"project",
				item.ProjectID,
				string(summary),
			},
			&res,
		); err != nil {
			return fmt.Errorf("record legacy policy deletion audit: %w", err)
		}
		auditsWritten++
	}
	if auditsWritten != len(legacy) || deletedTotal != int64(auditsWritten) {
		return fmt.Errorf("delete legacy message policies: count mismatch deleted=%d ids=%d audits=%d", deletedTotal, len(legacy), auditsWritten)
	}

	if err := runMPRDHook(ctx, func() func(context.Context) error { return beforeMPLegacyDeleteCommitHook }); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit legacy message policy cleanup: %w", err)
	}
	committed = true
	slog.Info("deleted legacy old-format message policies before schema migration", "deleted_count", len(legacy))
	return nil
}

func tableExistsInTx(ctx context.Context, tx dialect.Tx, dial, table string) (bool, error) {
	switch dial {
	case dialect.SQLite:
		return sqliteTableExistsInTx(ctx, tx, table)
	case dialect.Postgres:
		_, exists, err := postgresTableOIDInTx(ctx, tx, table)
		return exists, err
	default:
		return false, fmt.Errorf("unsupported dialect %q", dial)
	}
}

// wrapMessagePolicyNotNullRaceError annotates a Schema.Create NOT NULL failure
// caused by a concurrent legacy NULL-chain insert between step 2 and
// Schema.Create (V2). Non-matching errors are returned unchanged.
func wrapMessagePolicyNotNullRaceError(ctx context.Context, client *ent.Client, err error) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) &&
		pgErr.Code == pgNotNullViolation &&
		pgErr.TableName == "message_policies" &&
		pgErr.ColumnName == "chain" {
		return fmt.Errorf("%s: %w", mpConcurrentRaceErrPrefix, err)
	}
	var sqliteErr interface{ Code() int }
	if errors.As(err, &sqliteErr) && sqliteErr.Code() == sqliteConstraintNotNull {
		if hasNullChainRows(ctx, client) {
			return fmt.Errorf("%s: %w", mpConcurrentRaceErrPrefix, err)
		}
	}
	return err
}

func hasNullChainRows(ctx context.Context, client *ent.Client) bool {
	var rows entsql.Rows
	if err := client.Driver().Query(ctx, "SELECT 1 FROM message_policies WHERE chain IS NULL LIMIT 1", []any{}, &rows); err != nil {
		return false
	}
	defer func() { _ = rows.Close() }()
	return rows.Next()
}

type retiredReasonStripSummary struct {
	PolicyID       string `json:"policy_id"`
	ProjectID      string `json:"project_id"`
	Name           string `json:"name"`
	RemovedKey     string `json:"removed_key"`
	RemovedOutcome string `json:"removed_outcome"`
}

// MigrateStripMessagePolicyChainDisabled removes the retired "chain_disabled"
// key from stored message_policies.on_failed_reasons maps and writes one
// content-free MutationAudit record per modified row in a single Ent
// transaction. Every other column on surviving rows (including revision,
// updated_at, updated_by, and chain) is untouched. When zero rows contain
// "chain_disabled", it executes zero UPDATE or INSERT statements.
func MigrateStripMessagePolicyChainDisabled(ctx context.Context, client *ent.Client) error {
	dial := client.Driver().Dialect()
	switch dial {
	case dialect.SQLite, dialect.Postgres:
	default:
		return fmt.Errorf("strip retired message policy reasons: unsupported dialect %q", dial)
	}

	tx, err := client.Tx(ctx)
	if err != nil {
		return fmt.Errorf("begin strip retired message policy reasons: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	selectSQL := "SELECT id, project_id, name, on_failed_reasons FROM message_policies WHERE on_failed_reasons IS NOT NULL ORDER BY name ASC, id ASC"
	if dial == dialect.Postgres {
		selectSQL += " FOR UPDATE"
	}

	var rows entsql.Rows
	if err := tx.Client().Driver().Query(ctx, selectSQL, []any{}, &rows); err != nil {
		return fmt.Errorf("select message policies with on_failed_reasons: %w", err)
	}

	type candidate struct {
		id             string
		projectID      string
		name           string
		removedOutcome string
		nextRaw        any // nil (SQL NULL) or JSON string
	}
	var updates []candidate
	for rows.Next() {
		var (
			id, projectID, name string
			rawReasons          sql.NullString
		)
		if err := rows.Scan(&id, &projectID, &name, &rawReasons); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan message policy on_failed_reasons: %w", err)
		}
		if !rawReasons.Valid || rawReasons.String == "" {
			continue
		}
		var m map[string]string
		if err := json.Unmarshal([]byte(rawReasons.String), &m); err != nil {
			_ = rows.Close()
			return fmt.Errorf("parse on_failed_reasons for policy %s: %w", id, err)
		}
		outcome, hasRetired := m[mpRetiredReasonChainDis]
		if !hasRetired {
			continue
		}
		delete(m, mpRetiredReasonChainDis)
		var nextRaw any
		if len(m) > 0 {
			enc, err := json.Marshal(m)
			if err != nil {
				_ = rows.Close()
				return fmt.Errorf("marshal on_failed_reasons for policy %s: %w", id, err)
			}
			nextRaw = string(enc)
		}
		updates = append(updates, candidate{
			id:             id,
			projectID:      projectID,
			name:           name,
			removedOutcome: outcome,
			nextRaw:        nextRaw,
		})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate message policy on_failed_reasons: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close message policy on_failed_reasons rows: %w", err)
	}

	if len(updates) == 0 {
		return nil
	}

	updSQL := fmt.Sprintf(
		"UPDATE message_policies SET on_failed_reasons = %s WHERE id = %s",
		sqlPlaceholder(dial, 1),
		sqlPlaceholder(dial, 2),
	)
	for _, u := range updates {
		var res sql.Result
		if err := tx.Client().Driver().Exec(ctx, updSQL, []any{u.nextRaw, u.id}, &res); err != nil {
			return fmt.Errorf("strip chain_disabled from policy %s: %w", u.id, err)
		}
		summary, err := json.Marshal(retiredReasonStripSummary{
			PolicyID:       u.id,
			ProjectID:      u.projectID,
			Name:           u.name,
			RemovedKey:     mpRetiredReasonChainDis,
			RemovedOutcome: u.removedOutcome,
		})
		if err != nil {
			return fmt.Errorf("marshal retired reason strip audit summary: %w", err)
		}
		if _, err := tx.MutationAudit.Create().
			SetMutationType(store.MutationTypeMessagePolicyRetiredReasonStripped).
			SetActorPrincipalKind(mpMigrationActorKind).
			SetActorPrincipalID(mpMigrationActorID).
			SetTargetType("project").
			SetTargetID(u.projectID).
			SetBeforeSummary(string(summary)).
			Save(ctx); err != nil {
			return fmt.Errorf("record retired reason strip audit for policy %s: %w", u.id, err)
		}
	}

	if err := runMPRDHook(ctx, func() func(context.Context) error { return beforeMPStripCommitHook }); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit strip retired message policy reasons: %w", err)
	}
	committed = true
	slog.Info("stripped retired chain_disabled key from message policies", "updated_count", len(updates))
	return nil
}
