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

//go:build !no_sqlite

package entadapter

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

// PostgreSQL integration tests for the R-D message_policies migration:
// pre-Schema.Create legacy row deletion (step 2), chain NOT NULL (step 3),
// transactional legacy column drop with SET LOCAL lock_timeout (step 4),
// retired chain_disabled key strip (step 5), and cross-replica serialization
// under CompositeStore.MigrateWithSchemaLock.
//
// Always compiled; skipped unless built with `-tags integration` and
// SCION_TEST_POSTGRES_URL is set:
//
//	SCION_TEST_POSTGRES_URL='postgres://user:pass@host:5432/postgres?sslmode=disable' \
//	  go test -tags integration -run 'TestMessagePolicyRD_.*_Postgres' ./pkg/store/entadapter/

const preRDMessagePoliciesDDLPostgres = `
CREATE TABLE message_policies (
	id uuid NOT NULL,
	project_id uuid NOT NULL,
	name character varying NOT NULL,
	description character varying NOT NULL DEFAULT '',
	enabled boolean NOT NULL DEFAULT true,
	mode character varying NOT NULL DEFAULT 'shadow',
	scope jsonb NOT NULL,
	violation_rule character varying NOT NULL,
	system_one_rule character varying NULL,
	system_one_refs jsonb NULL,
	chain jsonb NULL,
	on_uncertain character varying NOT NULL DEFAULT '',
	on_failed character varying NOT NULL DEFAULT 'admit',
	on_failed_reasons jsonb NULL,
	reject_reason character varying NOT NULL DEFAULT '',
	reject_remediation character varying NOT NULL DEFAULT '',
	revision bigint NOT NULL DEFAULT 1,
	created_by character varying NOT NULL DEFAULT '',
	updated_by character varying NOT NULL DEFAULT '',
	created_at timestamptz NOT NULL,
	updated_at timestamptz NOT NULL,
	PRIMARY KEY (id)
);
CREATE UNIQUE INDEX messagepolicy_project_id_name ON message_policies (project_id, name);
CREATE INDEX messagepolicy_project_id_enabled ON message_policies (project_id, enabled);
`

const preview3MessagePoliciesDDLPostgres = `
CREATE TABLE message_policies (
	id uuid NOT NULL,
	project_id uuid NOT NULL,
	name character varying NOT NULL,
	description character varying NOT NULL DEFAULT '',
	enabled boolean NOT NULL DEFAULT true,
	mode character varying NOT NULL DEFAULT 'shadow',
	scope jsonb NOT NULL,
	violation_rule character varying NOT NULL,
	system_one_rule character varying NULL,
	system_one_refs jsonb NULL,
	on_uncertain character varying NOT NULL DEFAULT '',
	on_failed character varying NOT NULL DEFAULT 'admit',
	on_failed_reasons jsonb NULL,
	reject_reason character varying NOT NULL DEFAULT '',
	reject_remediation character varying NOT NULL DEFAULT '',
	revision bigint NOT NULL DEFAULT 1,
	created_by character varying NOT NULL DEFAULT '',
	updated_by character varying NOT NULL DEFAULT '',
	created_at timestamptz NOT NULL,
	updated_at timestamptz NOT NULL,
	PRIMARY KEY (id)
);
CREATE UNIQUE INDEX messagepolicy_project_id_name ON message_policies (project_id, name);
CREATE INDEX messagepolicy_project_id_enabled ON message_policies (project_id, enabled);
`

// preview3MutationAuditsDDLPostgres matches v0.4.0-preview.3 (fc5021dc), which
// did not yet have the session_mode column.
const preview3MutationAuditsDDLPostgres = `
CREATE TABLE mutation_audits (
	id uuid NOT NULL,
	timestamp timestamptz NOT NULL,
	mutation_type character varying NOT NULL,
	actor_principal_kind character varying NOT NULL,
	actor_principal_id character varying NOT NULL,
	target_type character varying NOT NULL,
	target_id character varying NOT NULL,
	before_summary character varying NULL,
	after_summary character varying NULL,
	PRIMARY KEY (id)
);
`

const rdSampleChainJSONPG = `{"version":1,"steps":[{"id":"s1","role":"violation","dialect":"cel","expr":"message.body.contains(\"forbidden\")"}],"reject_reason":"Chain reason","reject_remediation":"Chain remediation"}`

func pgColumnNotNull(t *testing.T, db *sql.DB, table, col string) (exists bool, notNull bool) {
	t.Helper()
	err := db.QueryRow(`
		SELECT attnotnull
		FROM pg_attribute
		WHERE attrelid = to_regclass($1)
		  AND attname = $2
		  AND attnum > 0
		  AND NOT attisdropped
	`, table, col).Scan(&notNull)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false
	}
	require.NoError(t, err)
	return true, notNull
}

func seedPreRDPostgresRows(t *testing.T, db *sql.DB, projectID string) (legA, legB, chainKeep, chainStripPartial, chainStripOnly string) {
	t.Helper()
	legA = uuid.NewString()
	legB = uuid.NewString()
	chainKeep = uuid.NewString()
	chainStripPartial = uuid.NewString()
	chainStripOnly = uuid.NewString()
	ts := "2026-12-01T00:00:00Z"

	_, err := db.Exec(`
		INSERT INTO message_policies (
			id, project_id, name, description, enabled, mode, scope,
			violation_rule, system_one_rule, system_one_refs, chain,
			on_uncertain, on_failed, on_failed_reasons,
			reject_reason, reject_remediation, revision,
			created_by, updated_by, created_at, updated_at
		) VALUES
		($1, $6, 'pg-legacy-enforce', 'legacy a', true, 'enforce', '{"surfaces":["agent_to_user"]}'::jsonb,
		 'message.body.contains("PG-SECRET-RULE-ALPHA")', '{"prompt":"PG-SECRET-S1"}', NULL, NULL,
		 'admit', 'reject', NULL, 'PG-SECRET-REASON', 'PG-SECRET-REM', 3, 'u1', 'u1', $7, $7),
		($2, $6, 'pg-legacy-shadow', 'legacy b', false, 'shadow', '{"surfaces":["agent_to_user"]}'::jsonb,
		 'message.body.contains("PG-SECRET-RULE-BETA")', NULL, NULL, NULL,
		 '', 'admit', NULL, '', '', 1, 'u1', 'u1', $7, $7),
		($3, $6, 'pg-chain-ordinary', 'keep byte-identical', true, 'enforce', '{"surfaces":["agent_to_user"]}'::jsonb,
		 'true', NULL, NULL, $8::jsonb,
		 'admit', 'reject', '{"cost_limit":"reject"}'::jsonb, 'sentinel', '', 5, 'u2', 'u2', $7, $7),
		($4, $6, 'pg-chain-strip-partial', 'strip one key', true, 'shadow', '{"surfaces":["agent_to_user"]}'::jsonb,
		 'true', NULL, NULL, $8::jsonb,
		 'admit', 'admit', '{"chain_disabled":"reject","cost_limit":"admit"}'::jsonb, 'sentinel', '', 7, 'u2', 'u2', $7, $7),
		($5, $6, 'pg-chain-strip-only', 'strip sole key to NULL', true, 'enforce', '{"surfaces":["agent_to_user"]}'::jsonb,
		 'true', NULL, NULL, $8::jsonb,
		 '', 'reject', '{"chain_disabled":"admit"}'::jsonb, 'sentinel', '', 4, 'u2', 'u2', $7, $7)
	`, legA, legB, chainKeep, chainStripPartial, chainStripOnly, projectID, ts, rdSampleChainJSONPG)
	require.NoError(t, err)
	return
}

func TestMessagePolicyRD_PreChainSchema_Preview34_Postgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	t.Run("zero_rows_migrates_cleanly", func(t *testing.T) {
		url := enttest.NewEmptySchemaURL(t)
		cs := openMigrateLockStore(t, url)
		_, err := cs.DB().ExecContext(ctx, preview3MessagePoliciesDDLPostgres+preview3MutationAuditsDDLPostgres)
		require.NoError(t, err)

		require.NoError(t, cs.MigrateWithSchemaLock(ctx))

		exists, notNull := pgColumnNotNull(t, cs.DB(), "message_policies", "chain")
		assert.True(t, exists)
		assert.True(t, notNull)
		for _, legacy := range []string{"violation_rule", "system_one_rule", "reject_reason", "reject_remediation"} {
			ex, _ := pgColumnNotNull(t, cs.DB(), "message_policies", legacy)
			assert.False(t, ex, "legacy column %s must be dropped", legacy)
		}
	})

	t.Run("legacy_rows_deleted_with_preview3_audits", func(t *testing.T) {
		url := enttest.NewEmptySchemaURL(t)
		cs := openMigrateLockStore(t, url)
		_, err := cs.DB().ExecContext(ctx, preview3MessagePoliciesDDLPostgres+preview3MutationAuditsDDLPostgres)
		require.NoError(t, err)

		projectID := uuid.NewString()
		polID := uuid.NewString()
		_, err = cs.DB().ExecContext(ctx, `
			INSERT INTO message_policies (
				id, project_id, name, description, enabled, mode, scope,
				violation_rule, on_uncertain, on_failed, reject_reason, reject_remediation,
				revision, created_by, updated_by, created_at, updated_at
			) VALUES (
				$1, $2, 'pg-preview3-legacy', 'old', true, 'enforce', '{"surfaces":["agent_to_user"]}'::jsonb,
				'message.body.contains("PREVIEW3-SECRET")', '', 'reject', 'PREVIEW3-REASON', '',
				2, 'u1', 'u1', '2026-11-01T00:00:00Z', '2026-11-01T00:00:00Z'
			)
		`, polID, projectID)
		require.NoError(t, err)

		require.NoError(t, cs.MigrateWithSchemaLock(ctx))

		var remaining int
		require.NoError(t, cs.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM message_policies`).Scan(&remaining))
		assert.Equal(t, 0, remaining)

		audits, total, err := cs.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: store.MutationTypeMessagePolicyLegacyDeleted,
			TargetID:     projectID,
		})
		require.NoError(t, err)
		require.Equal(t, 1, total)
		assert.NotContains(t, audits[0].BeforeSummary, "PREVIEW3-SECRET")
		assert.NotContains(t, audits[0].BeforeSummary, "PREVIEW3-REASON")
		assert.Contains(t, audits[0].BeforeSummary, polID)
	})

	t.Run("unexpected_schema_missing_both_chain_and_violation_rule_errors_without_deleting", func(t *testing.T) {
		url := enttest.NewEmptySchemaURL(t)
		cs := openMigrateLockStore(t, url)
		_, err := cs.DB().ExecContext(ctx, `
			CREATE TABLE message_policies (
				id uuid PRIMARY KEY,
				project_id uuid NOT NULL,
				name character varying NOT NULL,
				mode character varying NOT NULL DEFAULT 'shadow',
				enabled boolean NOT NULL DEFAULT true
			);
		`+preview3MutationAuditsDDLPostgres)
		require.NoError(t, err)
		_, err = cs.DB().ExecContext(ctx,
			`INSERT INTO message_policies (id, project_id, name, mode, enabled) VALUES ($1, $2, 'mystery', 'enforce', true)`,
			uuid.NewString(), uuid.NewString())
		require.NoError(t, err)

		err = cs.MigrateWithSchemaLock(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected message_policies schema")

		var remaining int
		require.NoError(t, cs.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM message_policies`).Scan(&remaining))
		assert.Equal(t, 1, remaining, "failing probe must delete nothing")
	})
}

func TestMessagePolicyRD_DeleteLegacyDropColumnsAndStrip_Postgres(t *testing.T) {
	url := enttest.NewEmptySchemaURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	cs := openMigrateLockStore(t, url)
	_, err := cs.DB().ExecContext(ctx, preRDMessagePoliciesDDLPostgres+preview3MutationAuditsDDLPostgres)
	require.NoError(t, err)

	projectID := uuid.NewString()
	legA, legB, chainKeep, chainStripPartial, chainStripOnly := seedPreRDPostgresRows(t, cs.DB(), projectID)

	const survivorCols = `id, project_id, name, description, enabled, mode, scope::text, system_one_refs::text, chain::text, on_uncertain, on_failed, on_failed_reasons::text, revision, created_by, updated_by, created_at, updated_at`
	beforeKeep := snapshotRawRowStrings(t, cs.DB(), `SELECT `+survivorCols+` FROM message_policies WHERE id = $1`, chainKeep)
	require.Len(t, beforeKeep, 1)

	var beforePartialRev, beforeOnlyRev int64
	var beforePartialUpdatedAt, beforeOnlyUpdatedAt time.Time
	require.NoError(t, cs.DB().QueryRowContext(ctx, `SELECT revision, updated_at FROM message_policies WHERE id = $1`, chainStripPartial).Scan(&beforePartialRev, &beforePartialUpdatedAt))
	require.NoError(t, cs.DB().QueryRowContext(ctx, `SELECT revision, updated_at FROM message_policies WHERE id = $1`, chainStripOnly).Scan(&beforeOnlyRev, &beforeOnlyUpdatedAt))

	require.NoError(t, cs.MigrateWithSchemaLock(ctx))

	// 1. Legacy columns dropped, chain is NOT NULL.
	exists, notNull := pgColumnNotNull(t, cs.DB(), "message_policies", "chain")
	assert.True(t, exists)
	assert.True(t, notNull)
	for _, legacy := range []string{"violation_rule", "system_one_rule", "reject_reason", "reject_remediation"} {
		ex, _ := pgColumnNotNull(t, cs.DB(), "message_policies", legacy)
		assert.False(t, ex, "legacy column %s must be dropped", legacy)
	}

	// 2. Legacy rows deleted, survivors remain.
	var totalRows int
	require.NoError(t, cs.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM message_policies`).Scan(&totalRows))
	assert.Equal(t, 3, totalRows)

	// 3. Ordinary chain survivor is byte-identical across all 17 columns.
	afterKeep := snapshotRawRowStrings(t, cs.DB(), `SELECT `+survivorCols+` FROM message_policies WHERE id = $1`, chainKeep)
	assert.Equal(t, beforeKeep, afterKeep, "ordinary chain survivor must be byte-identical across R-D")

	// 4. chain_disabled stripped cleanly without touching revision or updated_at.
	var afterPartialRev, afterOnlyRev int64
	var afterPartialUpdatedAt, afterOnlyUpdatedAt time.Time
	var partialReasons, onlyReasons sql.NullString
	require.NoError(t, cs.DB().QueryRowContext(ctx, `SELECT revision, updated_at, on_failed_reasons::text FROM message_policies WHERE id = $1`, chainStripPartial).Scan(&afterPartialRev, &afterPartialUpdatedAt, &partialReasons))
	require.NoError(t, cs.DB().QueryRowContext(ctx, `SELECT revision, updated_at, on_failed_reasons::text FROM message_policies WHERE id = $1`, chainStripOnly).Scan(&afterOnlyRev, &afterOnlyUpdatedAt, &onlyReasons))
	assert.Equal(t, beforePartialRev, afterPartialRev)
	assert.True(t, beforePartialUpdatedAt.Equal(afterPartialUpdatedAt))
	require.True(t, partialReasons.Valid)
	assert.JSONEq(t, `{"cost_limit":"admit"}`, partialReasons.String)
	assert.Equal(t, beforeOnlyRev, afterOnlyRev)
	assert.True(t, beforeOnlyUpdatedAt.Equal(afterOnlyUpdatedAt))
	assert.False(t, onlyReasons.Valid, "empty on_failed_reasons after strip must be NULL")

	// 5. Exact content-free audits for delete (2) and strip (2).
	delAudits, delTotal, err := cs.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyLegacyDeleted,
		TargetID:     projectID,
	})
	require.NoError(t, err)
	require.Equal(t, 2, delTotal)
	delIDs := make(map[string]bool)
	for _, a := range delAudits {
		assert.NotContains(t, a.BeforeSummary, "PG-SECRET")
		var payload struct {
			PolicyID string `json:"policy_id"`
		}
		require.NoError(t, json.Unmarshal([]byte(a.BeforeSummary), &payload))
		delIDs[payload.PolicyID] = true
	}
	assert.True(t, delIDs[legA])
	assert.True(t, delIDs[legB])

	_, stripTotal, err := cs.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyRetiredReasonStripped,
		TargetID:     projectID,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, stripTotal)

	// 6. Second MigrateWithSchemaLock is a zero-write no-op.
	require.NoError(t, cs.MigrateWithSchemaLock(ctx))
	_, delTotal2, err := cs.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyLegacyDeleted,
		TargetID:     projectID,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, delTotal2)
	_, stripTotal2, err := cs.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyRetiredReasonStripped,
		TargetID:     projectID,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, stripTotal2)
}

func TestMessagePolicyRD_FaultRollbackRaceAndResumability_Postgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	t.Run("missing_mutation_audits_refuses_unaudited_delete", func(t *testing.T) {
		url := enttest.NewEmptySchemaURL(t)
		cs := openMigrateLockStore(t, url)
		_, err := cs.DB().ExecContext(ctx, preRDMessagePoliciesDDLPostgres)
		require.NoError(t, err)
		seedPreRDPostgresRows(t, cs.DB(), uuid.NewString())

		err = cs.MigrateWithSchemaLock(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "mutation_audits")

		var total int
		require.NoError(t, cs.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM message_policies`).Scan(&total))
		assert.Equal(t, 5, total, "no rows deleted when mutation_audits is missing")
	})

	t.Run("drop_column_mid_tx_fault_rolls_back_all_drops_and_retry_succeeds", func(t *testing.T) {
		url := enttest.NewEmptySchemaURL(t)
		cs := openMigrateLockStore(t, url)
		_, err := cs.DB().ExecContext(ctx, preRDMessagePoliciesDDLPostgres+preview3MutationAuditsDDLPostgres)
		require.NoError(t, err)
		seedPreRDPostgresRows(t, cs.DB(), uuid.NewString())

		injected := errors.New("injected pg mid-drop fault")
		entc.SetBeforeMessagePolicyDropColumnHookForTest(func(_ context.Context, col string) error {
			if col == "system_one_rule" {
				return injected
			}
			return nil
		})
		t.Cleanup(func() { entc.SetBeforeMessagePolicyDropColumnHookForTest(nil) })

		err = cs.MigrateWithSchemaLock(ctx)
		require.ErrorIs(t, err, injected)

		// Because Postgres DDL is transactional, even violation_rule (first column) was rolled back!
		for _, legacy := range []string{"violation_rule", "system_one_rule", "reject_reason", "reject_remediation"} {
			ex, _ := pgColumnNotNull(t, cs.DB(), "message_policies", legacy)
			assert.True(t, ex, "column %s must survive rolled-back drop tx", legacy)
		}

		// Clear fault -> retry drops all 4 columns and completes step 5.
		entc.SetBeforeMessagePolicyDropColumnHookForTest(nil)
		require.NoError(t, cs.MigrateWithSchemaLock(ctx))
		for _, legacy := range []string{"violation_rule", "system_one_rule", "reject_reason", "reject_remediation"} {
			ex, _ := pgColumnNotNull(t, cs.DB(), "message_policies", legacy)
			assert.False(t, ex, "column %s must be dropped on retry", legacy)
		}
	})

	t.Run("concurrent_legacy_write_race_23502_fails_closed_and_next_run_cleans_it", func(t *testing.T) {
		url := enttest.NewEmptySchemaURL(t)
		cs := openMigrateLockStore(t, url)
		_, err := cs.DB().ExecContext(ctx, preRDMessagePoliciesDDLPostgres+preview3MutationAuditsDDLPostgres)
		require.NoError(t, err)
		projectID := uuid.NewString()
		seedPreRDPostgresRows(t, cs.DB(), projectID)

		raceID := uuid.NewString()
		fired := false
		entc.SetMessagePolicyRDMigrationHooksForTest(
			nil,
			func(ctx context.Context) error {
				if fired {
					return nil
				}
				fired = true
				_, execErr := cs.DB().ExecContext(ctx, `
					INSERT INTO message_policies (
						id, project_id, name, description, enabled, mode, scope,
						violation_rule, chain, on_uncertain, on_failed,
						reject_reason, reject_remediation, revision,
						created_by, updated_by, created_at, updated_at
					) VALUES (
						$1, $2, 'pg-race-legacy', 'inserted mid-migration', true, 'enforce', '{"surfaces":["agent_to_user"]}'::jsonb,
						'true', NULL, '', 'reject', '', '', 1, 'u1', 'u1', '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z'
					)
				`, raceID, projectID)
				return execErr
			},
			nil,
			nil,
			nil,
		)
		t.Cleanup(func() { entc.SetMessagePolicyRDMigrationHooksForTest(nil, nil, nil, nil, nil) })

		err = cs.MigrateWithSchemaLock(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "concurrent legacy write detected; no schema change was committed. Restart the hub (it cleans up on the next start); a snapshot restore is not needed even if rollback guidance suggests one")

		// Next run cleans the 1 raced row (total 3 delete audits) and completes cleanly.
		entc.SetMessagePolicyRDMigrationHooksForTest(nil, nil, nil, nil, nil)
		require.NoError(t, cs.MigrateWithSchemaLock(ctx))

		_, delTotal, err := cs.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: store.MutationTypeMessagePolicyLegacyDeleted,
			TargetID:     projectID,
		})
		require.NoError(t, err)
		assert.Equal(t, 3, delTotal)
	})
}

// TestMessagePolicyRD_ConcurrentReplicasWithSchemaLock_Postgres verifies both:
//  1. Holding LockSchemaMigration externally blocks MigrateWithSchemaLock before
//     step 2 runs (isolating DB advisory lock serialization from in-process
//     autoMigrateSem).
//  2. Two independent CompositeStore replicas racing on a pre-R-D schema both
//     succeed with exact audit counts and zero duplicate audits.
func TestMessagePolicyRD_ConcurrentReplicasWithSchemaLock_Postgres(t *testing.T) {
	url := enttest.NewEmptySchemaURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	cs1 := openMigrateLockStore(t, url)
	cs2 := openMigrateLockStore(t, url)
	require.NoError(t, cs1.DB().PingContext(ctx))
	require.NoError(t, cs2.DB().PingContext(ctx))

	_, err := cs1.DB().ExecContext(ctx, preRDMessagePoliciesDDLPostgres+preview3MutationAuditsDDLPostgres)
	require.NoError(t, err)
	projectID := uuid.NewString()
	seedPreRDPostgresRows(t, cs1.DB(), projectID)

	// Part 1: Hold the schema-migration advisory lock externally; cs2 must block
	// before step 2 runs (proving cross-replica DB lock serialization).
	holderDB, err := sql.Open("pgx", url)
	require.NoError(t, err)
	t.Cleanup(func() { _ = holderDB.Close() })
	holder, err := holderDB.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = holder.Close() })
	_, err = holder.ExecContext(ctx, "SELECT pg_advisory_lock($1)", int64(store.LockSchemaMigration))
	require.NoError(t, err)
	held := true
	t.Cleanup(func() {
		if held {
			_, _ = holder.ExecContext(context.Background(), "SELECT pg_advisory_unlock($1)", int64(store.LockSchemaMigration))
		}
	})

	cs2Done := make(chan error, 1)
	go func() {
		cs2Done <- cs2.MigrateWithSchemaLock(ctx)
	}()

	select {
	case err := <-cs2Done:
		t.Fatalf("cs2 finished while external holder held LockSchemaMigration (err=%v)", err)
	case <-time.After(300 * time.Millisecond):
		// Still blocked on the advisory lock; confirm step 2 has NOT deleted legacy rows yet.
		var count int
		require.NoError(t, cs1.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM message_policies`).Scan(&count))
		assert.Equal(t, 5, count, "step 2 must not execute while another replica holds the schema lock")
	}

	_, err = holder.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", int64(store.LockSchemaMigration))
	require.NoError(t, err)
	held = false
	require.NoError(t, <-cs2Done)

	// Part 2: Both replicas re-run concurrently after release; both succeed with exact audit totals.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	start := make(chan struct{})
	for i, s := range []*CompositeStore{cs1, cs2} {
		wg.Add(1)
		go func(idx int, cs *CompositeStore) {
			defer wg.Done()
			<-start
			errs[idx] = cs.MigrateWithSchemaLock(ctx)
		}(i, s)
	}
	close(start)
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])

	_, delTotal, err := cs1.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyLegacyDeleted,
		TargetID:     projectID,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, delTotal)

	_, stripTotal, err := cs1.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyRetiredReasonStripped,
		TargetID:     projectID,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, stripTotal)

	// Confirm the 2 legacy rows are gone and 3 survivors remain.
	var remaining []string
	rows, err := cs1.DB().QueryContext(ctx, `SELECT name FROM message_policies ORDER BY name`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		remaining = append(remaining, name)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, "pg-chain-ordinary,pg-chain-strip-only,pg-chain-strip-partial", strings.Join(remaining, ","))
}

type pgSQLSpyTx struct {
	dialect.Tx
	log       *[]string
	failQuery func(query string) error
}

func (s *pgSQLSpyTx) Exec(ctx context.Context, query string, args, v any) error {
	*s.log = append(*s.log, "EXEC: "+query)
	return s.Tx.Exec(ctx, query, args, v)
}

func (s *pgSQLSpyTx) Query(ctx context.Context, query string, args, v any) error {
	*s.log = append(*s.log, "QUERY: "+query)
	if s.failQuery != nil {
		if err := s.failQuery(query); err != nil {
			return err
		}
	}
	return s.Tx.Query(ctx, query, args, v)
}

type pgSQLSpyDriver struct {
	dialect.Driver
	log       *[]string
	failQuery func(query string) error
}

func (s *pgSQLSpyDriver) Tx(ctx context.Context) (dialect.Tx, error) {
	tx, err := s.Driver.Tx(ctx)
	if err != nil {
		return nil, err
	}
	return &pgSQLSpyTx{Tx: tx, log: s.log, failQuery: s.failQuery}, nil
}

// TestMessagePolicyRD_Step2ScopeSpy_Postgres verifies triggers-arch F-1:
// on real PostgreSQL across both schema shapes (preview.5 with chain and
// preview.3 without chain), step 2 touches ONLY message_policies +
// mutation_audits (plus pg_attribute/to_regclass catalog probes), uses
// FOR UPDATE and chunked DELETE WHERE id IN (...), and never selects a
// chain IS NOT NULL row.
func TestMessagePolicyRD_Step2ScopeSpy_Postgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	for _, tc := range []struct {
		name           string
		ddl            string
		hasChain       bool
		wantPredicate  string
		wantSurvivorCt int
	}{
		{"preview5_with_chain", preRDMessagePoliciesDDLPostgres + preview3MutationAuditsDDLPostgres, true, "WHERE chain IS NULL", 3},
		{"preview3_without_chain", preview3MessagePoliciesDDLPostgres + preview3MutationAuditsDDLPostgres, false, "FROM message_policies ORDER BY", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := enttest.NewEmptySchemaURL(t)
			cs := openMigrateLockStore(t, url)
			_, err := cs.DB().ExecContext(ctx, tc.ddl)
			require.NoError(t, err)

			projectID := uuid.NewString()
			if tc.hasChain {
				seedPreRDPostgresRows(t, cs.DB(), projectID)
			} else {
				_, err = cs.DB().ExecContext(ctx, `
					INSERT INTO message_policies (
						id, project_id, name, description, enabled, mode, scope,
						violation_rule, on_uncertain, on_failed, reject_reason, reject_remediation,
						revision, created_by, updated_by, created_at, updated_at
					) VALUES (
						$1, $2, 'pg-spy-p3-row', '', true, 'enforce', '{"surfaces":["agent_to_user"]}'::jsonb,
						'true', '', 'reject', '', '', 1, 'u1', 'u1', '2026-11-20T00:00:00Z', '2026-11-20T00:00:00Z'
					)
				`, uuid.NewString(), projectID)
				require.NoError(t, err)
			}

			var stmts []string
			spyClient := ent.NewClient(ent.Driver(&pgSQLSpyDriver{
				Driver: cs.client.Driver(),
				log:    &stmts,
			}))
			require.NoError(t, entc.DeleteLegacyMessagePoliciesBeforeSchemaCreateForTest(ctx, spyClient))

			var sawSelect, sawDeleteByID, sawAuditInsert bool
			for _, st := range stmts {
				if strings.HasPrefix(st, "QUERY: ") {
					assert.True(t,
						strings.Contains(st, "to_regclass") ||
							strings.Contains(st, "pg_attribute") ||
							strings.Contains(st, "FROM message_policies"),
						"unexpected table queried by step 2 on PG: %s", st)
					if strings.Contains(st, "FROM message_policies") {
						sawSelect = true
						assert.Contains(t, st, tc.wantPredicate)
						assert.Contains(t, st, "FOR UPDATE")
					}
				} else if strings.HasPrefix(st, "EXEC: ") {
					assert.True(t,
						strings.Contains(st, "DELETE FROM message_policies WHERE id IN (") ||
							strings.Contains(st, "INSERT INTO mutation_audits ("),
						"step 2 on PG must only DELETE message_policies by id list and INSERT into mutation_audits; got: %s", st)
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
			require.NoError(t, cs.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM message_policies`).Scan(&remaining))
			assert.Equal(t, tc.wantSurvivorCt, remaining)
		})
	}
}

// TestMessagePolicyRD_ProbeErrorDeletesNothing_Postgres verifies audit-rd S2-L1:
// if the pg_attribute catalog probe returns an error on PostgreSQL, step 2
// fails closed and issues zero DELETE or INSERT statements.
func TestMessagePolicyRD_ProbeErrorDeletesNothing_Postgres(t *testing.T) {
	url := enttest.NewEmptySchemaURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	cs := openMigrateLockStore(t, url)
	_, err := cs.DB().ExecContext(ctx, preRDMessagePoliciesDDLPostgres+preview3MutationAuditsDDLPostgres)
	require.NoError(t, err)
	seedPreRDPostgresRows(t, cs.DB(), uuid.NewString())

	injected := errors.New("injected postgres pg_attribute failure")
	var stmts []string
	spyClient := ent.NewClient(ent.Driver(&pgSQLSpyDriver{
		Driver: cs.client.Driver(),
		log:    &stmts,
		failQuery: func(query string) error {
			if strings.Contains(query, "pg_attribute") {
				return injected
			}
			return nil
		},
	}))

	err = entc.DeleteLegacyMessagePoliciesBeforeSchemaCreateForTest(ctx, spyClient)
	require.ErrorIs(t, err, injected)

	for _, st := range stmts {
		assert.False(t, strings.HasPrefix(st, "EXEC: "), "failing pg_attribute probe must issue zero DELETE/INSERT statements; got %s", st)
	}
	var remaining int
	require.NoError(t, cs.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM message_policies`).Scan(&remaining))
	assert.Equal(t, 5, remaining, "all seeded rows must remain untouched on PG probe error")
}
