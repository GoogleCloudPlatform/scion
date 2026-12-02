// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

//go:build !no_sqlite

package entc

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"entgo.io/ent/dialect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// preRDMessagePoliciesDDLSQLite matches the exact pre-R-D Ent-generated SQLite
// DDL for message_policies (at origin/main 4557f7f4d, before R-D).
const preRDMessagePoliciesDDLSQLite = `
CREATE TABLE message_policies (
	id uuid NOT NULL PRIMARY KEY,
	project_id uuid NOT NULL,
	name varchar(63) NOT NULL,
	description text NOT NULL DEFAULT '',
	enabled bool NOT NULL DEFAULT true,
	mode text NOT NULL DEFAULT 'shadow',
	scope json NOT NULL,
	violation_rule text NOT NULL,
	system_one_rule text NOT NULL DEFAULT '',
	system_one_refs json NULL,
	chain json NULL,
	on_uncertain varchar(16) NOT NULL DEFAULT '',
	on_failed text NOT NULL,
	on_failed_reasons json NULL,
	reject_reason text NOT NULL DEFAULT '',
	reject_remediation text NOT NULL DEFAULT '',
	revision integer NOT NULL DEFAULT 1,
	created_by text NOT NULL DEFAULT '',
	updated_by text NOT NULL DEFAULT '',
	created_at datetime NOT NULL,
	updated_at datetime NOT NULL
);
CREATE UNIQUE INDEX messagepolicy_project_id_name ON message_policies (project_id, name);
CREATE INDEX messagepolicy_project_id_enabled_name ON message_policies (project_id, enabled, name);
`

// preview3MessagePoliciesDDLSQLite matches v0.4.0-preview.3 (fc5021dc):
// no chain column; legacy columns present.
const preview3MessagePoliciesDDLSQLite = `
CREATE TABLE message_policies (
	id uuid NOT NULL PRIMARY KEY,
	project_id uuid NOT NULL,
	name varchar(63) NOT NULL,
	description text NOT NULL DEFAULT '',
	enabled bool NOT NULL DEFAULT true,
	mode text NOT NULL DEFAULT 'shadow',
	scope json NOT NULL,
	violation_rule text NOT NULL,
	system_one_rule text NOT NULL DEFAULT '',
	system_one_refs json NULL,
	on_uncertain varchar(16) NOT NULL DEFAULT '',
	on_failed text NOT NULL,
	on_failed_reasons json NULL,
	reject_reason text NOT NULL DEFAULT '',
	reject_remediation text NOT NULL DEFAULT '',
	revision integer NOT NULL DEFAULT 1,
	created_by text NOT NULL DEFAULT '',
	updated_by text NOT NULL DEFAULT '',
	created_at datetime NOT NULL,
	updated_at datetime NOT NULL
);
CREATE UNIQUE INDEX messagepolicy_project_id_name ON message_policies (project_id, name);
CREATE INDEX messagepolicy_project_id_enabled_name ON message_policies (project_id, enabled, name);
`

// preview3MutationAuditsDDLSQLite matches v0.4.0-preview.3 (fc5021dc):
// notably lacks the later session_mode column.
const preview3MutationAuditsDDLSQLite = `
CREATE TABLE mutation_audits (
	id uuid NOT NULL PRIMARY KEY,
	timestamp datetime NOT NULL,
	mutation_type text NOT NULL,
	actor_principal_kind text NOT NULL,
	actor_principal_id text NOT NULL,
	actor_credential_id text NULL,
	actor_credential_type text NULL,
	target_type text NOT NULL,
	target_id text NOT NULL,
	before_summary text NULL,
	after_summary text NULL,
	can_delegate_result text NULL,
	can_delegate_reason text NULL,
	credential_name text NULL,
	credential_boundary_kind text NULL,
	credential_boundary_project_id text NULL,
	credential_labels text NULL,
	correlation_id text NULL,
	executor_kind text NULL,
	executor_id text NULL,
	actor_agent_id text NULL,
	authorizing_user_id text NULL,
	source_grant_id text NULL,
	parent_grant_id text NULL,
	delegation_edge_id text NULL,
	exchange_agent_credential_id text NULL,
	actor_kind text NULL,
	agent_delegation_code text NULL,
	provenance_basis text NULL
);
`

const retainedMPColsSQL = `SELECT id, project_id, name, description, enabled, mode, scope, system_one_refs, chain, on_uncertain, on_failed, on_failed_reasons, revision, created_by, updated_by, created_at, updated_at FROM message_policies ORDER BY name ASC`

func openRawSQLiteForRDTest(t *testing.T, name string) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	db, err := sql.Open("sqlite", withUTCTimezone(path))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return path, db
}

func snapshotRawRowsSQLite(t *testing.T, db *sql.DB, query string) []string {
	t.Helper()
	rows, err := db.Query(query)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	require.NoError(t, err)
	var out []string
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		require.NoError(t, rows.Scan(ptrs...))
		parts := make([]string, len(cols))
		for i, c := range cols {
			if vals[i].Valid {
				parts[i] = c + "=" + vals[i].String
			} else {
				parts[i] = c + "=<NULL>"
			}
		}
		out = append(out, strings.Join(parts, "|"))
	}
	require.NoError(t, rows.Err())
	return out
}

func seedPreRDMessagePolicyRows(t *testing.T, db *sql.DB, projectID string) (legacyIDs []string) {
	t.Helper()
	ts := "2026-12-01 12:00:00+00:00"
	scope := `{"surfaces":["agent_to_user"],"sender":{"all_agents":true}}`
	chainCEL := `{"v":1,"steps":[{"id":"s1","role":"violation","dialect":"cel","expr":"message.body.contains(\"secret\")"}],"reject_reason":"blocked","reject_remediation":"remove secret"}`
	chainS1 := `{"v":1,"steps":[{"id":"j1","role":"judgment","dialect":"system_one","system_one":{"dialect":"system_one","inputs":["message.body"],"spec":{"version":1}},"verdict_mapping":{"flag":"violate"}}],"reject_reason":"s1 blocked"}`

	// 2 legacy NULL-chain rows
	for i, name := range []string{"legacy-one", "legacy-two"} {
		id := uuid.New().String()
		legacyIDs = append(legacyIDs, id)
		_, err := db.Exec(`INSERT INTO message_policies
			(id, project_id, name, description, enabled, mode, scope, violation_rule, system_one_rule, system_one_refs, chain, on_uncertain, on_failed, on_failed_reasons, reject_reason, reject_remediation, revision, created_by, updated_by, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL, '', 'reject', NULL, 'legacy reason', 'legacy rem', 1, 'u1', 'u1', ?, ?)`,
			id, projectID, name, fmt.Sprintf("legacy %d", i), true, "enforce", scope, "message.body.contains('bad')", "", ts, ts)
		require.NoError(t, err)
	}

	// Row A: chain with on_failed_reasons = NULL
	_, err := db.Exec(`INSERT INTO message_policies
		(id, project_id, name, description, enabled, mode, scope, violation_rule, system_one_rule, system_one_refs, chain, on_uncertain, on_failed, on_failed_reasons, reject_reason, reject_remediation, revision, created_by, updated_by, created_at, updated_at)
		VALUES (?, ?, 'row-a-null-reasons', 'desc a', 1, 'enforce', ?, 'true', '', NULL, ?, '', 'reject', NULL, 'sentinel', '', 3, 'u1', 'u2', ?, ?)`,
		uuid.New().String(), projectID, scope, chainCEL, ts, ts)
	require.NoError(t, err)

	// Row B: chain with on_failed_reasons = {"cost_limit":"admit"} (no chain_disabled)
	_, err = db.Exec(`INSERT INTO message_policies
		(id, project_id, name, description, enabled, mode, scope, violation_rule, system_one_rule, system_one_refs, chain, on_uncertain, on_failed, on_failed_reasons, reject_reason, reject_remediation, revision, created_by, updated_by, created_at, updated_at)
		VALUES (?, ?, 'row-b-other-reasons', 'desc b', 1, 'shadow', ?, 'true', '', NULL, ?, '', 'admit', '{"cost_limit":"admit"}', 'sentinel', '', 4, 'u1', 'u2', ?, ?)`,
		uuid.New().String(), projectID, scope, chainCEL, ts, ts)
	require.NoError(t, err)

	// Row C: chain with mixed on_failed_reasons (chain_disabled + cost_limit)
	_, err = db.Exec(`INSERT INTO message_policies
		(id, project_id, name, description, enabled, mode, scope, violation_rule, system_one_rule, system_one_refs, chain, on_uncertain, on_failed, on_failed_reasons, reject_reason, reject_remediation, revision, created_by, updated_by, created_at, updated_at)
		VALUES (?, ?, 'row-c-mixed-reasons', 'desc c', 1, 'enforce', ?, 'true', '', NULL, ?, '', 'reject', '{"chain_disabled":"reject","cost_limit":"admit"}', 'sentinel', '', 5, 'u1', 'u2', ?, ?)`,
		uuid.New().String(), projectID, scope, chainCEL, ts, ts)
	require.NoError(t, err)

	// Row D: chain with ONLY chain_disabled
	_, err = db.Exec(`INSERT INTO message_policies
		(id, project_id, name, description, enabled, mode, scope, violation_rule, system_one_rule, system_one_refs, chain, on_uncertain, on_failed, on_failed_reasons, reject_reason, reject_remediation, revision, created_by, updated_by, created_at, updated_at)
		VALUES (?, ?, 'row-d-only-chain-disabled', 'desc d', 1, 'enforce', ?, 'true', '', NULL, ?, '', 'reject', '{"chain_disabled":"admit"}', 'sentinel', '', 6, 'u1', 'u2', ?, ?)`,
		uuid.New().String(), projectID, scope, chainCEL, ts, ts)
	require.NoError(t, err)

	// Row E: multi-step judgment chain with system_one_refs
	_, err = db.Exec(`INSERT INTO message_policies
		(id, project_id, name, description, enabled, mode, scope, violation_rule, system_one_rule, system_one_refs, chain, on_uncertain, on_failed, on_failed_reasons, reject_reason, reject_remediation, revision, created_by, updated_by, created_at, updated_at)
		VALUES (?, ?, 'row-e-judgment', 'desc e', 1, 'enforce', ?, 'true', '', '["default-s1"]', ?, 'reject', 'reject', NULL, 'sentinel', '', 7, 'u1', 'u2', ?, ?)`,
		uuid.New().String(), projectID, scope, chainS1, ts, ts)
	require.NoError(t, err)

	return legacyIDs
}

func TestMessagePolicyRD_PreChainSchema_Preview34_SQLite(t *testing.T) {
	ctx := context.Background()

	t.Run("zero rows migrates cleanly", func(t *testing.T) {
		path, rawDB := openRawSQLiteForRDTest(t, "p3-empty.db")
		_, err := rawDB.Exec(preview3MessagePoliciesDDLSQLite + preview3MutationAuditsDDLSQLite)
		require.NoError(t, err)
		require.NoError(t, rawDB.Close())

		client, err := OpenSQLite(path, PoolConfig{MaxOpenConns: 1})
		require.NoError(t, err)
		defer func() { _ = client.Close() }()

		require.NoError(t, AutoMigrate(ctx, client))

		db := SQLDB(client.Driver())
		cols := sqliteTableColumns(t, db, "message_policies")
		assert.True(t, cols["chain"])
		for _, dropped := range messagePolicyLegacyColumns {
			assert.False(t, cols[dropped], "legacy column %s must be absent", dropped)
		}
		var auditCount int
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM mutation_audits").Scan(&auditCount))
		assert.Equal(t, 0, auditCount)
	})

	t.Run("legacy rows deleted with preview.3 mutation_audits", func(t *testing.T) {
		path, rawDB := openRawSQLiteForRDTest(t, "p3-legacy.db")
		_, err := rawDB.Exec(preview3MessagePoliciesDDLSQLite + preview3MutationAuditsDDLSQLite)
		require.NoError(t, err)

		projID := uuid.New().String()
		polID := uuid.New().String()
		_, err = rawDB.Exec(`INSERT INTO message_policies
			(id, project_id, name, description, enabled, mode, scope, violation_rule, system_one_rule, on_uncertain, on_failed, reject_reason, reject_remediation, revision, created_by, updated_by, created_at, updated_at)
			VALUES (?, ?, 'old-p3-pol', '', 1, 'enforce', '{"surfaces":["agent_to_user"]}', 'message.body.contains("SECRET_RULE_TEXT")', '', '', 'reject', '', '', 1, 'u1', 'u1', '2026-11-20 00:00:00+00:00', '2026-11-20 00:00:00+00:00')`,
			polID, projID)
		require.NoError(t, err)
		require.NoError(t, rawDB.Close())

		client, err := OpenSQLite(path, PoolConfig{MaxOpenConns: 1})
		require.NoError(t, err)
		defer func() { _ = client.Close() }()

		require.NoError(t, AutoMigrate(ctx, client))

		db := SQLDB(client.Driver())
		var rowCount int
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM message_policies").Scan(&rowCount))
		assert.Equal(t, 0, rowCount)

		var mutType, actorID, summary string
		require.NoError(t, db.QueryRow("SELECT mutation_type, actor_principal_id, before_summary FROM mutation_audits").Scan(&mutType, &actorID, &summary))
		assert.Equal(t, store.MutationTypeMessagePolicyLegacyDeleted, mutType)
		assert.Equal(t, mpMigrationActorID, actorID)
		assert.Contains(t, summary, polID)
		assert.NotContains(t, summary, "SECRET_RULE_TEXT", "audit must be content-free")
	})

	t.Run("unexpected schema missing both chain and violation_rule errors without deleting", func(t *testing.T) {
		path, rawDB := openRawSQLiteForRDTest(t, "unexpected.db")
		_, err := rawDB.Exec(`CREATE TABLE message_policies (id uuid NOT NULL PRIMARY KEY, project_id uuid NOT NULL, name text NOT NULL, mode text NOT NULL, enabled bool NOT NULL);
			INSERT INTO message_policies VALUES ('00000000-0000-0000-0000-000000000001', '00000000-0000-0000-0000-000000000002', 'x', 'shadow', 1);`)
		require.NoError(t, err)
		require.NoError(t, rawDB.Close())

		client, err := OpenSQLite(path, PoolConfig{MaxOpenConns: 1})
		require.NoError(t, err)
		defer func() { _ = client.Close() }()

		err = AutoMigrate(ctx, client)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected message_policies schema")

		var count int
		require.NoError(t, SQLDB(client.Driver()).QueryRow("SELECT COUNT(*) FROM message_policies").Scan(&count))
		assert.Equal(t, 1, count, "must delete 0 rows on unexpected schema")
	})
}

func TestMessagePolicyRD_DeleteLegacyRebuildAndStrip_SQLite(t *testing.T) {
	ctx := context.Background()
	path, rawDB := openRawSQLiteForRDTest(t, "pre-rd.db")
	_, err := rawDB.Exec(preRDMessagePoliciesDDLSQLite + preview3MutationAuditsDDLSQLite)
	require.NoError(t, err)

	projID := uuid.New().String()
	legacyIDs := seedPreRDMessagePolicyRows(t, rawDB, projID)
	beforeSurvivors := snapshotRawRowsSQLite(t, rawDB, retainedMPColsSQL+" -- pre")
	// Filter out legacy rows from beforeSurvivors (legacy-one, legacy-two sort before row-*)
	var expectedBefore []string
	for _, s := range beforeSurvivors {
		if !strings.Contains(s, "name=legacy-") {
			expectedBefore = append(expectedBefore, s)
		}
	}
	require.Len(t, expectedBefore, 5)
	require.NoError(t, rawDB.Close())

	client, err := OpenSQLite(path, PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	// Capture SQLite Atlas rebuild plan via autoMigrateOptions BEFORE running AutoMigrate.
	var planBuf bytes.Buffer
	require.NoError(t, client.Schema.WriteTo(ctx, &planBuf, autoMigrateOptions(dialect.SQLite)...))
	planSQL := planBuf.String()
	assert.Contains(t, planSQL, "CREATE TABLE `new_message_policies`", "SQLite must rebuild message_policies")
	assert.NotContains(t, planSQL, "IFNULL(`chain`", "chain must not get an IFNULL default")
	for _, retainedCol := range []string{"id", "project_id", "name", "description", "enabled", "mode", "scope", "system_one_refs", "chain", "on_uncertain", "on_failed", "on_failed_reasons", "revision", "created_by", "updated_by", "created_at", "updated_at"} {
		assert.Contains(t, planSQL, "`"+retainedCol+"`", "rebuild plan must preserve column %s", retainedCol)
	}

	// Run AutoMigrate 3x to verify idempotency.
	require.NoError(t, AutoMigrate(ctx, client))
	db := SQLDB(client.Driver())

	// Seed a decision row and re-run 2 more times to verify decisions untouched & 0 extra audits.
	decID := uuid.New().String()
	_, err = db.Exec(`INSERT INTO message_policy_decisions (id, project_id, policy_id, policy_name, policy_revision, mode, surface, sender_kind, sender_id, recipient_kind, recipient_id, class, action, reason, created_at)
		VALUES (?, ?, ?, 'row-a-null-reasons', 3, 'enforce', 'agent_to_user', 'agent', 'a1', 'user', 'u1', 'pass', 'admitted', '', '2026-12-01 12:00:00+00:00')`,
		decID, projID, uuid.New().String())
	require.NoError(t, err)

	require.NoError(t, AutoMigrate(ctx, client))
	require.NoError(t, AutoMigrate(ctx, client))

	// Verify all 4 legacy columns are gone.
	cols := sqliteTableColumns(t, db, "message_policies")
	for _, dropped := range messagePolicyLegacyColumns {
		assert.False(t, cols[dropped], "legacy column %s must be dropped", dropped)
	}

	// Verify chain is NOT NULL: raw NULL insert must fail.
	_, err = db.Exec(`INSERT INTO message_policies (id, project_id, name, description, enabled, mode, scope, chain, on_uncertain, on_failed, revision, created_by, updated_by, created_at, updated_at)
		VALUES (?, ?, 'null-chain-test', '', 1, 'shadow', '{}', NULL, '', 'admit', 1, '', '', '2026-12-01 00:00:00+00:00', '2026-12-01 00:00:00+00:00')`,
		uuid.New().String(), projID)
	require.Error(t, err, "chain NOT NULL must reject NULL insert")

	// Verify unique (project_id, name) index survived the SQLite rebuild (A-N4).
	_, err = db.Exec(`INSERT INTO message_policies (id, project_id, name, description, enabled, mode, scope, chain, on_uncertain, on_failed, revision, created_by, updated_by, created_at, updated_at)
		VALUES (?, ?, 'row-a-null-reasons', '', 1, 'shadow', '{}', '{"v":1,"steps":[]}', '', 'admit', 1, '', '', '2026-12-01 00:00:00+00:00', '2026-12-01 00:00:00+00:00')`,
		uuid.New().String(), projID)
	require.Error(t, err, "unique (project_id, name) index must survive SQLite rebuild")

	// Verify 17-column raw-row byte-identity on Rows A, B, E and exact key-only strip on Rows C, D.
	afterRows := snapshotRawRowsSQLite(t, db, retainedMPColsSQL)
	require.Len(t, afterRows, 5)
	assert.Equal(t, expectedBefore[0], afterRows[0], "Row A must be byte-identical")
	assert.Equal(t, expectedBefore[1], afterRows[1], "Row B must be byte-identical")
	assert.Equal(t, expectedBefore[4], afterRows[4], "Row E must be byte-identical")

	wantC := strings.Replace(expectedBefore[2], `on_failed_reasons={"chain_disabled":"reject","cost_limit":"admit"}`, `on_failed_reasons={"cost_limit":"admit"}`, 1)
	wantD := strings.Replace(expectedBefore[3], `on_failed_reasons={"chain_disabled":"admit"}`, `on_failed_reasons=<NULL>`, 1)
	assert.Equal(t, wantC, afterRows[2], "Row C must differ ONLY by chain_disabled key removal")
	assert.Equal(t, wantD, afterRows[3], "Row D must differ ONLY by chain_disabled -> NULL")

	// Verify decision row count unchanged.
	var decCount int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM message_policy_decisions").Scan(&decCount))
	assert.Equal(t, 1, decCount)

	// Verify exact audit counts (2 legacy_deleted + 2 retired_reason_stripped, 0 duplicates after 3x runs).
	var delAudits, stripAudits int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM mutation_audits WHERE mutation_type = ?", store.MutationTypeMessagePolicyLegacyDeleted).Scan(&delAudits))
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM mutation_audits WHERE mutation_type = ?", store.MutationTypeMessagePolicyRetiredReasonStripped).Scan(&stripAudits))
	assert.Equal(t, len(legacyIDs), delAudits)
	assert.Equal(t, 2, stripAudits)
}

func TestMessagePolicyRD_FaultRollbackRaceAndResumability_SQLite(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { SetMessagePolicyRDMigrationHooksForTest(nil, nil, nil, nil, nil) })

	t.Run("missing mutation_audits refuses unaudited delete", func(t *testing.T) {
		path, rawDB := openRawSQLiteForRDTest(t, "no-audits.db")
		_, err := rawDB.Exec(preRDMessagePoliciesDDLSQLite)
		require.NoError(t, err)
		seedPreRDMessagePolicyRows(t, rawDB, uuid.New().String())
		require.NoError(t, rawDB.Close())

		client, err := OpenSQLite(path, PoolConfig{MaxOpenConns: 1})
		require.NoError(t, err)
		defer func() { _ = client.Close() }()

		err = AutoMigrate(ctx, client)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "mutation_audits table is missing")

		var count int
		require.NoError(t, SQLDB(client.Driver()).QueryRow("SELECT COUNT(*) FROM message_policies WHERE chain IS NULL").Scan(&count))
		assert.Equal(t, 2, count, "must delete 0 legacy rows when mutation_audits is missing")
	})

	t.Run("pre-commit fault on delete and strip rolls back cleanly and retry succeeds", func(t *testing.T) {
		path, rawDB := openRawSQLiteForRDTest(t, "fault-rollback.db")
		_, err := rawDB.Exec(preRDMessagePoliciesDDLSQLite + preview3MutationAuditsDDLSQLite)
		require.NoError(t, err)
		seedPreRDMessagePolicyRows(t, rawDB, uuid.New().String())
		require.NoError(t, rawDB.Close())

		client, err := OpenSQLite(path, PoolConfig{MaxOpenConns: 1})
		require.NoError(t, err)
		defer func() { _ = client.Close() }()
		db := SQLDB(client.Driver())

		// 1. Pre-commit fault on step 2 (delete)
		SetMessagePolicyRDMigrationHooksForTest(func(context.Context) error { return errors.New("injected delete fault") }, nil, nil, nil, nil)
		err = AutoMigrate(ctx, client)
		require.ErrorContains(t, err, "injected delete fault")
		var nullCount, delAudits int
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM message_policies WHERE chain IS NULL").Scan(&nullCount))
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM mutation_audits WHERE mutation_type = ?", store.MutationTypeMessagePolicyLegacyDeleted).Scan(&delAudits))
		assert.Equal(t, 2, nullCount)
		assert.Equal(t, 0, delAudits)

		// 2. Crash after step 2 commits and before Schema.Create
		SetMessagePolicyRDMigrationHooksForTest(nil, func(context.Context) error { return errors.New("injected crash after delete") }, nil, nil, nil)
		err = AutoMigrate(ctx, client)
		require.ErrorContains(t, err, "injected crash after delete")
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM message_policies WHERE chain IS NULL").Scan(&nullCount))
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM mutation_audits WHERE mutation_type = ?", store.MutationTypeMessagePolicyLegacyDeleted).Scan(&delAudits))
		assert.Equal(t, 0, nullCount)
		assert.Equal(t, 2, delAudits)

		// 3. Pre-commit fault on step 5 (strip)
		SetMessagePolicyRDMigrationHooksForTest(nil, nil, nil, nil, func(context.Context) error { return errors.New("injected strip fault") })
		err = AutoMigrate(ctx, client)
		require.ErrorContains(t, err, "injected strip fault")
		var stripAudits int
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM mutation_audits WHERE mutation_type = ?", store.MutationTypeMessagePolicyRetiredReasonStripped).Scan(&stripAudits))
		assert.Equal(t, 0, stripAudits)

		// 4. Retry with no faults: succeeds with exact audit counts (zero duplicates).
		SetMessagePolicyRDMigrationHooksForTest(nil, nil, nil, nil, nil)
		require.NoError(t, AutoMigrate(ctx, client))
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM mutation_audits WHERE mutation_type = ?", store.MutationTypeMessagePolicyLegacyDeleted).Scan(&delAudits))
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM mutation_audits WHERE mutation_type = ?", store.MutationTypeMessagePolicyRetiredReasonStripped).Scan(&stripAudits))
		assert.Equal(t, 2, delAudits)
		assert.Equal(t, 2, stripAudits)
	})

	t.Run("concurrent legacy write race fails closed and next run cleans it (V2-L2 / V2)", func(t *testing.T) {
		path, rawDB := openRawSQLiteForRDTest(t, "race.db")
		_, err := rawDB.Exec(preRDMessagePoliciesDDLSQLite + preview3MutationAuditsDDLSQLite)
		require.NoError(t, err)
		projID := uuid.New().String()
		seedPreRDMessagePolicyRows(t, rawDB, projID)
		require.NoError(t, rawDB.Close())

		client, err := OpenSQLite(path, PoolConfig{MaxOpenConns: 1})
		require.NoError(t, err)
		defer func() { _ = client.Close() }()
		db := SQLDB(client.Driver())

		// Inject a concurrent legacy NULL-chain write right after step 2 commits, before Schema.Create.
		racedID := uuid.New().String()
		SetMessagePolicyRDMigrationHooksForTest(nil, func(ctx context.Context) error {
			_, insErr := db.ExecContext(ctx, `INSERT INTO message_policies
				(id, project_id, name, description, enabled, mode, scope, violation_rule, system_one_rule, chain, on_uncertain, on_failed, reject_reason, reject_remediation, revision, created_by, updated_by, created_at, updated_at)
				VALUES (?, ?, 'raced-legacy', '', 1, 'enforce', '{"surfaces":["agent_to_user"]}', 'true', '', NULL, '', 'reject', '', '', 1, 'u1', 'u1', '2026-12-01 12:00:00+00:00', '2026-12-01 12:00:00+00:00')`,
				racedID, projID)
			return insErr
		}, nil, nil, nil)

		err = AutoMigrate(ctx, client)
		require.Error(t, err)
		assert.Contains(t, err.Error(), mpConcurrentRaceErrPrefix)

		// Schema must still have legacy columns intact (rebuild rolled back).
		cols := sqliteTableColumns(t, db, "message_policies")
		assert.True(t, cols["violation_rule"])

		// Clear hook and retry: next run deletes the raced row with 1 additional audit (total 3) and succeeds.
		SetMessagePolicyRDMigrationHooksForTest(nil, nil, nil, nil, nil)
		require.NoError(t, AutoMigrate(ctx, client))
		var delAudits int
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM mutation_audits WHERE mutation_type = ?", store.MutationTypeMessagePolicyLegacyDeleted).Scan(&delAudits))
		assert.Equal(t, 3, delAudits)
	})

	t.Run("fresh DB is a clean no-op", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "fresh.db")
		client, err := OpenSQLite(path, PoolConfig{MaxOpenConns: 1})
		require.NoError(t, err)
		defer func() { _ = client.Close() }()
		require.NoError(t, AutoMigrate(ctx, client))
		var audits int
		require.NoError(t, SQLDB(client.Driver()).QueryRow("SELECT COUNT(*) FROM mutation_audits").Scan(&audits))
		assert.Equal(t, 0, audits)
	})
}

type sqlSpyTx struct {
	dialect.Tx
	log       *[]string
	failQuery func(query string) error
}

func (s *sqlSpyTx) Exec(ctx context.Context, query string, args, v any) error {
	*s.log = append(*s.log, "EXEC: "+query)
	return s.Tx.Exec(ctx, query, args, v)
}

func (s *sqlSpyTx) Query(ctx context.Context, query string, args, v any) error {
	*s.log = append(*s.log, "QUERY: "+query)
	if s.failQuery != nil {
		if err := s.failQuery(query); err != nil {
			return err
		}
	}
	return s.Tx.Query(ctx, query, args, v)
}

type sqlSpyDriver struct {
	dialect.Driver
	log       *[]string
	failQuery func(query string) error
}

func (s *sqlSpyDriver) Tx(ctx context.Context) (dialect.Tx, error) {
	tx, err := s.Driver.Tx(ctx)
	if err != nil {
		return nil, err
	}
	return &sqlSpyTx{Tx: tx, log: s.log, failQuery: s.failQuery}, nil
}

func TestMessagePolicyRD_Step2ScopeSpy_SQLite(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name           string
		ddl            string
		hasChain       bool
		wantPredicate  string
		wantSurvivorCt int
	}{
		{"preview5_with_chain", preRDMessagePoliciesDDLSQLite + preview3MutationAuditsDDLSQLite, true, "WHERE chain IS NULL", 5},
		{"preview3_without_chain", preview3MessagePoliciesDDLSQLite + preview3MutationAuditsDDLSQLite, false, "FROM message_policies ORDER BY", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, rawDB := openRawSQLiteForRDTest(t, tc.name+".db")
			_, err := rawDB.Exec(tc.ddl)
			require.NoError(t, err)
			projID := uuid.New().String()
			if tc.hasChain {
				seedPreRDMessagePolicyRows(t, rawDB, projID)
			} else {
				_, err = rawDB.Exec(`INSERT INTO message_policies
					(id, project_id, name, description, enabled, mode, scope, violation_rule, system_one_rule, on_uncertain, on_failed, reject_reason, reject_remediation, revision, created_by, updated_by, created_at, updated_at)
					VALUES (?, ?, 'p3-row', '', 1, 'enforce', '{"surfaces":["agent_to_user"]}', 'true', '', '', 'reject', '', '', 1, 'u1', 'u1', '2026-11-20 00:00:00+00:00', '2026-11-20 00:00:00+00:00')`,
					uuid.New().String(), projID)
				require.NoError(t, err)
			}
			require.NoError(t, rawDB.Close())

			baseClient, err := OpenSQLite(path, PoolConfig{MaxOpenConns: 1})
			require.NoError(t, err)
			defer func() { _ = baseClient.Close() }()

			var stmts []string
			spyClient := ent.NewClient(ent.Driver(&sqlSpyDriver{Driver: baseClient.Driver(), log: &stmts}))
			require.NoError(t, deleteLegacyMessagePoliciesBeforeSchemaCreate(ctx, spyClient))

			var sawSelect, sawDeleteByID, sawAuditInsert bool
			for _, st := range stmts {
				if strings.HasPrefix(st, "QUERY: ") {
					assert.True(t,
						strings.Contains(st, "sqlite_master") ||
							strings.Contains(st, "pragma_table_info('message_policies')") ||
							strings.Contains(st, "FROM message_policies"),
						"unexpected table queried by step 2: %s", st)
					if strings.Contains(st, "FROM message_policies") {
						sawSelect = true
						assert.Contains(t, st, tc.wantPredicate)
					}
				} else if strings.HasPrefix(st, "EXEC: ") {
					assert.True(t,
						strings.Contains(st, "DELETE FROM message_policies WHERE id IN (") ||
							strings.Contains(st, "INSERT INTO mutation_audits ("),
						"step 2 must only DELETE message_policies by id list and INSERT into mutation_audits; got: %s", st)
					if strings.Contains(st, "DELETE FROM message_policies") {
						sawDeleteByID = true
						if tc.hasChain {
							assert.Contains(t, st, "AND chain IS NULL")
						}
					}
					if strings.Contains(st, "INSERT INTO mutation_audits") {
						sawAuditInsert = true
					}
				}
			}
			assert.True(t, sawSelect && sawDeleteByID && sawAuditInsert)

			var remaining int
			require.NoError(t, SQLDB(baseClient.Driver()).QueryRow("SELECT COUNT(*) FROM message_policies").Scan(&remaining))
			assert.Equal(t, tc.wantSurvivorCt, remaining)
		})
	}
}

// TestMessagePolicyRD_ProbeErrorDeletesNothing_SQLite verifies audit-rd S2-L1:
// if the pragma_table_info('message_policies') catalog probe returns an error,
// step 2 fails closed and issues zero DELETE or INSERT statements.
func TestMessagePolicyRD_ProbeErrorDeletesNothing_SQLite(t *testing.T) {
	ctx := context.Background()
	path, rawDB := openRawSQLiteForRDTest(t, "probe-err.db")
	_, err := rawDB.Exec(preRDMessagePoliciesDDLSQLite + preview3MutationAuditsDDLSQLite)
	require.NoError(t, err)
	seedPreRDMessagePolicyRows(t, rawDB, uuid.New().String())
	require.NoError(t, rawDB.Close())

	baseClient, err := OpenSQLite(path, PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	defer func() { _ = baseClient.Close() }()

	injected := errors.New("injected sqlite pragma_table_info failure")
	var stmts []string
	spyClient := ent.NewClient(ent.Driver(&sqlSpyDriver{
		Driver: baseClient.Driver(),
		log:    &stmts,
		failQuery: func(query string) error {
			if strings.Contains(query, "pragma_table_info('message_policies')") {
				return injected
			}
			return nil
		},
	}))

	err = deleteLegacyMessagePoliciesBeforeSchemaCreate(ctx, spyClient)
	require.ErrorIs(t, err, injected)

	for _, st := range stmts {
		assert.False(t, strings.HasPrefix(st, "EXEC: "), "failing probe must issue zero DELETE/INSERT statements; got %s", st)
	}
	var remaining int
	require.NoError(t, SQLDB(baseClient.Driver()).QueryRow("SELECT COUNT(*) FROM message_policies").Scan(&remaining))
	assert.Equal(t, 7, remaining, "all seeded rows must remain untouched on probe error")
}

func sqliteTableColumns(t *testing.T, db *sql.DB, table string) map[string]bool {
	t.Helper()
	rows, err := db.Query("SELECT name FROM pragma_table_info('" + table + "')")
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	cols := map[string]bool{}
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		cols[name] = true
	}
	require.NoError(t, rows.Err())
	return cols
}

// Keep json import exercised if needed for audit JSON validation.
var _ = json.Valid
