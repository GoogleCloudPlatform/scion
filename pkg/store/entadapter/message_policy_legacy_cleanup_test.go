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
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func sampleChainPolicy(projectID, name string, withChainDisabledReason bool) *store.MessagePolicy {
	pol := sampleMessagePolicy(projectID, name)
	pol.Chain = &store.MessagePolicyChain{
		Version: store.MessagePolicyChainVersion,
		Steps: []store.MessagePolicyStep{
			{
				ID:      "check",
				Role:    store.MessagePolicyStepRoleViolation,
				Dialect: store.MessagePolicyStepDialectCEL,
				Expr:    `message.body.contains("forbidden")`,
			},
		},
		RejectReason:      "Blocked by chain policy",
		RejectRemediation: "Remove forbidden phrase.",
	}
	if withChainDisabledReason {
		pol.OnFailedReasons = map[string]string{
			"chain_disabled": store.MessagePolicyOutcomeReject,
			"cost_limit":     store.MessagePolicyOutcomeAdmit,
		}
	}
	return pol
}

func openFileBackedSQLiteComposite(t *testing.T, dbPath string) (*CompositeStore, *sql.DB) {
	t.Helper()
	dsn := fmt.Sprintf("file:%s?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)", dbPath)
	client, err := entc.OpenSQLite(dsn, entc.PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })
	require.NoError(t, cs.Migrate(context.Background()))

	rawDB, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawDB.Close() })
	return cs, rawDB
}

func snapshotRawRowStrings(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.Query(query, args...)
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

func TestAuditFlagFoldedMessagePolicies_ActivatesOnceAndPreservesRows(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "flag-fold.db")
	cs, rawDB := openFileBackedSQLiteComposite(t, dbPath)

	// Seed persisted experiments with hub.message_policy_chains=false.
	expJSON := json.RawMessage(`{"overrides":{"hub.message_policies":true,"hub.message_policy_chains":false}}`)
	_, err := cs.UpsertHubSetting(ctx, "experiments", expJSON, "admin@example.com", -1, "managed")
	require.NoError(t, err)

	revBefore, err := cs.GetHubSetting(ctx, store.HubSettingsRevisionSection)
	require.NoError(t, err)

	projectID := uuid.NewString()
	polA := sampleChainPolicy(projectID, "chain-a", true)
	polB := sampleChainPolicy(projectID, "chain-b", false)
	require.NoError(t, cs.CreateMessagePolicy(ctx, polA))
	require.NoError(t, cs.CreateMessagePolicy(ctx, polB))

	beforeExp := snapshotRawRowStrings(t, rawDB,
		`SELECT id, section, value, revision, updated_by, origin, create_time, update_time FROM hub_settings WHERE section = 'experiments'`)
	beforePolicies := snapshotRawRowStrings(t, rawDB,
		`SELECT id, project_id, name, description, enabled, mode, scope, system_one_refs, chain, on_uncertain, on_failed, on_failed_reasons, revision, created_by, updated_by, created_at, updated_at FROM message_policies ORDER BY name ASC`)

	// First call: audits both chain rows and writes marker.
	activated, err := cs.AuditFlagFoldedMessagePolicies(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, activated)

	// Persisted experiments row and retained policy rows are byte-identical.
	afterExp := snapshotRawRowStrings(t, rawDB,
		`SELECT id, section, value, revision, updated_by, origin, create_time, update_time FROM hub_settings WHERE section = 'experiments'`)
	afterPolicies := snapshotRawRowStrings(t, rawDB,
		`SELECT id, project_id, name, description, enabled, mode, scope, system_one_refs, chain, on_uncertain, on_failed, on_failed_reasons, revision, created_by, updated_by, created_at, updated_at FROM message_policies ORDER BY name ASC`)
	assert.Equal(t, beforeExp, afterExp, "persisted experiments row must never be modified or deleted")
	assert.Equal(t, beforePolicies, afterPolicies, "retained message_policies rows must remain byte-identical")

	// Operational settings revision was NOT bumped by the non-operational marker.
	revAfter, err := cs.GetHubSetting(ctx, store.HubSettingsRevisionSection)
	require.NoError(t, err)
	assert.Equal(t, revBefore.Revision, revAfter.Revision)

	// Marker exists in hub_settings.
	marker, err := cs.GetHubSetting(ctx, store.HubSettingsMessagePolicyFlagFoldSection)
	require.NoError(t, err)
	assert.Equal(t, "seeded", marker.Origin)
	assert.Equal(t, "migration", marker.UpdatedBy)

	// Audits are content-free and cover both chain policies.
	audits, total, err := cs.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyFlagFoldActivated,
	})
	require.NoError(t, err)
	require.Equal(t, 2, total)
	names := make([]string, 0, len(audits))
	for _, a := range audits {
		assert.Equal(t, "system", a.ActorPrincipalKind)
		assert.Equal(t, "hub:startup_migration", a.ActorPrincipalID)
		assert.Equal(t, "project", a.TargetType)
		assert.Equal(t, projectID, a.TargetID)
		assert.Empty(t, a.BeforeSummary)
		assert.NotContains(t, a.AfterSummary, "forbidden")

		var s flagFoldActivationSummary
		require.NoError(t, json.Unmarshal([]byte(a.AfterSummary), &s))
		assert.Equal(t, "hub.message_policy_chains_folded", s.Reason)
		names = append(names, s.Name)
	}
	sort.Strings(names)
	assert.Equal(t, []string{"chain-a", "chain-b"}, names)

	// Second call (ordinary restart or re-upgrade after downgrade): no-op, no new audits.
	activated2, err := cs.AuditFlagFoldedMessagePolicies(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, activated2)

	_, total2, err := cs.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyFlagFoldActivated,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, total2)
}

func TestAuditFlagFoldedMessagePolicies_AlreadyEnabledEmitsZeroAudits(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "flag-fold-enabled.db")
	cs, _ := openFileBackedSQLiteComposite(t, dbPath)

	expJSON := json.RawMessage(`{"overrides":{"hub.message_policies":true,"hub.message_policy_chains":true}}`)
	_, err := cs.UpsertHubSetting(ctx, "experiments", expJSON, "admin@example.com", -1, "managed")
	require.NoError(t, err)

	projectID := uuid.NewString()
	require.NoError(t, cs.CreateMessagePolicy(ctx, sampleChainPolicy(projectID, "chain-already-on", false)))

	activated, err := cs.AuditFlagFoldedMessagePolicies(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, activated)

	_, total, err := cs.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyFlagFoldActivated,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, total)

	// Marker is still written so subsequent startups short-circuit.
	_, err = cs.GetHubSetting(ctx, store.HubSettingsMessagePolicyFlagFoldSection)
	require.NoError(t, err)
}

func TestAuditFlagFoldedMessagePolicies_PreCommitFaultRollbackAndRetry(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	mpStore := NewMessagePolicyStore(client)
	auditStore := NewMutationAuditStore(client)
	settingStore := NewHubSettingStore(client)

	projectID := uuid.NewString()
	require.NoError(t, mpStore.CreateMessagePolicy(ctx, sampleChainPolicy(projectID, "chain-fault", false)))

	injected := errors.New("simulated activation audit commit failure")
	mpStore.SetBeforeActivationAuditCommitHookForTest(func(context.Context) error { return injected })

	activated, err := mpStore.AuditFlagFoldedMessagePolicies(ctx)
	require.ErrorIs(t, err, injected)
	assert.Equal(t, 0, activated)

	// Both audit rows AND the hub_settings marker rolled back atomically.
	_, total, err := auditStore.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyFlagFoldActivated,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, total)

	_, err = settingStore.GetHubSetting(ctx, store.HubSettingsMessagePolicyFlagFoldSection)
	require.ErrorIs(t, err, store.ErrNotFound)

	// Clear fault and retry: audits once and commits marker.
	mpStore.SetBeforeActivationAuditCommitHookForTest(nil)
	activated, err = mpStore.AuditFlagFoldedMessagePolicies(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, activated)

	_, total, err = auditStore.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyFlagFoldActivated,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, total)

	_, err = settingStore.GetHubSetting(ctx, store.HubSettingsMessagePolicyFlagFoldSection)
	require.NoError(t, err)
}

// TestMessagePolicyRoundTrip_NoLegacyColumns verifies that post-R-D
// MessagePolicy CRUD persists and reloads strictly through the chain-only
// schema with zero legacy columns present.
func TestMessagePolicyRoundTrip_NoLegacyColumns(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "roundtrip-no-legacy.db")
	cs, rawDB := openFileBackedSQLiteComposite(t, dbPath)

	// Confirm the 4 legacy columns are absent from message_policies.
	rows, err := rawDB.Query(`PRAGMA table_info(message_policies)`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	cols := make(map[string]bool)
	for rows.Next() {
		var cid, notnull, pk int
		var name, colType string
		var dflt sql.NullString
		require.NoError(t, rows.Scan(&cid, &name, &colType, &notnull, &dflt, &pk))
		cols[name] = true
		if name == "chain" {
			assert.Equal(t, 1, notnull, "chain column must be NOT NULL")
		}
	}
	require.NoError(t, rows.Err())
	for _, retired := range []string{"violation_rule", "system_one_rule", "reject_reason", "reject_remediation"} {
		assert.False(t, cols[retired], "legacy column %s must not exist", retired)
	}

	projectID := uuid.NewString()
	pol := sampleChainPolicy(projectID, "roundtrip-chain", false)
	require.NoError(t, cs.CreateMessagePolicy(ctx, pol))

	got, err := cs.GetMessagePolicy(ctx, pol.ID)
	require.NoError(t, err)
	require.NotNil(t, got.Chain)
	assert.Equal(t, "Blocked by chain policy", got.Chain.RejectReason)
	assert.Equal(t, "Remove forbidden phrase.", got.Chain.RejectRemediation)

	got.Chain.RejectReason = "Updated chain reason"
	require.NoError(t, cs.UpdateMessagePolicy(ctx, got))

	reloaded, err := cs.GetMessagePolicy(ctx, pol.ID)
	require.NoError(t, err)
	require.NotNil(t, reloaded.Chain)
	assert.Equal(t, "Updated chain reason", reloaded.Chain.RejectReason)
	assert.Equal(t, int64(2), reloaded.Revision)
}

// TestMessagePolicyRD_MigrateWithSchemaLock_SQLite verifies review-rd O-2:
// running the full R-D migration on SQLite through the production startup path
// CompositeStore.MigrateWithSchemaLock (not only entc.AutoMigrate directly)
// deletes legacy NULL-chain rows with content-free audits, drops the 4 legacy
// columns, tightens chain to NOT NULL, strips retired on_failed_reasons["chain_disabled"],
// and preserves surviving chain rows.
func TestMessagePolicyRD_MigrateWithSchemaLock_SQLite(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "rd-schema-lock.db")
	dsn := fmt.Sprintf("file:%s?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)", dbPath)

	seedDB, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	_, err = seedDB.Exec(`
CREATE TABLE message_policies (
	id uuid NOT NULL,
	project_id uuid NOT NULL,
	name text NOT NULL,
	description text NOT NULL DEFAULT '',
	enabled bool NOT NULL DEFAULT true,
	mode text NOT NULL DEFAULT 'shadow',
	scope json NOT NULL,
	violation_rule text NOT NULL,
	system_one_rule text NULL DEFAULT '',
	system_one_refs json NULL,
	chain json NULL,
	on_uncertain text NOT NULL DEFAULT '',
	on_failed text NOT NULL DEFAULT 'admit',
	on_failed_reasons json NULL,
	reject_reason text NOT NULL DEFAULT '',
	reject_remediation text NOT NULL DEFAULT '',
	revision integer NOT NULL DEFAULT 1,
	created_by text NOT NULL DEFAULT '',
	updated_by text NOT NULL DEFAULT '',
	created_at datetime NOT NULL,
	updated_at datetime NOT NULL,
	PRIMARY KEY (id)
);
CREATE UNIQUE INDEX messagepolicy_project_id_name ON message_policies (project_id, name);
CREATE TABLE mutation_audits (
	id uuid NOT NULL,
	timestamp datetime NOT NULL,
	mutation_type text NOT NULL,
	actor_principal_kind text NOT NULL,
	actor_principal_id text NOT NULL,
	target_type text NOT NULL,
	target_id text NOT NULL,
	before_summary text NULL,
	after_summary text NULL,
	PRIMARY KEY (id)
);
`)
	require.NoError(t, err)

	projectID := uuid.NewString()
	legacyID := uuid.NewString()
	chainID := uuid.NewString()
	sampleChain := `{"version":1,"steps":[{"id":"v1","role":"violation","dialect":"cel","expr":"false"}],"reject_reason":"Chain reason"}`
	_, err = seedDB.Exec(`
		INSERT INTO message_policies (
			id, project_id, name, description, enabled, mode, scope,
			violation_rule, system_one_rule, chain, on_uncertain, on_failed,
			on_failed_reasons, reject_reason, reject_remediation, revision,
			created_by, updated_by, created_at, updated_at
		) VALUES
		(?, ?, 'sqlite-lock-legacy', '', 1, 'enforce', '{"surfaces":["agent_to_user"]}',
		 'message.body.contains("SECRET-LOCK")', '', NULL, '', 'reject', NULL, '', '', 1, 'u1', 'u1', '2026-12-01 00:00:00+00:00', '2026-12-01 00:00:00+00:00'),
		(?, ?, 'sqlite-lock-chain', '', 1, 'enforce', '{"surfaces":["agent_to_user"]}',
		 'true', '', ?, '', 'reject', '{"chain_disabled":"reject","cost_limit":"admit"}', 'sentinel', '', 4, 'u1', 'u1', '2026-12-01 00:00:00+00:00', '2026-12-01 00:00:00+00:00')
	`, legacyID, projectID, chainID, projectID, sampleChain)
	require.NoError(t, err)
	require.NoError(t, seedDB.Close())

	client, err := entc.OpenSQLite(dsn, entc.PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	require.NoError(t, cs.MigrateWithSchemaLock(ctx))

	// Legacy row deleted; surviving chain row kept with chain_disabled stripped and revision unchanged.
	_, err = cs.GetMessagePolicy(ctx, legacyID)
	require.ErrorIs(t, err, store.ErrNotFound)

	got, err := cs.GetMessagePolicy(ctx, chainID)
	require.NoError(t, err)
	assert.Equal(t, int64(4), got.Revision)
	assert.Equal(t, map[string]string{"cost_limit": "admit"}, got.OnFailedReasons)

	// Audits committed cleanly (1 delete + 1 strip).
	_, delTotal, err := cs.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyLegacyDeleted,
		TargetID:     projectID,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, delTotal)

	_, stripTotal, err := cs.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyRetiredReasonStripped,
		TargetID:     projectID,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, stripTotal)
}
