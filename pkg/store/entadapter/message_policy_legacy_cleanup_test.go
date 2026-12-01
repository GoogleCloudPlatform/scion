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
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strings"
	"sync"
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
	// Simulate D6 fail-closed sentinel written in legacy columns on chain rows.
	pol.ViolationRule = "false /* chain-policy-requires-newer-binary */"
	pol.SystemOneRule = ""
	pol.RejectReason = ""
	pol.RejectRemediation = ""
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

func TestDeleteLegacyMessagePolicies_ScopeContentFreeAuditAndByteIdentity(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy-cleanup.db")
	cs, rawDB := openFileBackedSQLiteComposite(t, dbPath)

	projectID := uuid.NewString()

	// 1. Chain-authored policy (ordinary)
	chainA := sampleChainPolicy(projectID, "chain-ordinary", false)
	chainA.Mode = store.MessagePolicyModeEnforce
	require.NoError(t, cs.CreateMessagePolicy(ctx, chainA))

	// 2. Chain-authored policy with on_failed_reasons["chain_disabled"]
	chainB := sampleChainPolicy(projectID, "chain-with-disabled-reason", true)
	chainB.Mode = store.MessagePolicyModeShadow
	require.NoError(t, cs.CreateMessagePolicy(ctx, chainB))

	// 3. Old-format (chain IS NULL) enforce policy with sensitive rule text
	legacyA := sampleMessagePolicy(projectID, "legacy-enforce")
	legacyA.Mode = store.MessagePolicyModeEnforce
	legacyA.ViolationRule = `message.body.contains("SECRET-RULE-TOKEN-ALPHA")`
	legacyA.SystemOneRule = `{"prompt":"SECRET-S1-PROMPT-ALPHA"}`
	legacyA.RejectReason = "SECRET-REJECT-REASON-ALPHA"
	legacyA.RejectRemediation = "SECRET-REMEDIATION-ALPHA"
	require.NoError(t, cs.CreateMessagePolicy(ctx, legacyA))

	// 4. Old-format (chain IS NULL) disabled shadow policy
	legacyB := sampleMessagePolicy(projectID, "legacy-shadow-disabled")
	legacyB.Mode = store.MessagePolicyModeShadow
	legacyB.Enabled = false
	legacyB.ViolationRule = `message.body.contains("SECRET-RULE-TOKEN-BETA")`
	require.NoError(t, cs.CreateMessagePolicy(ctx, legacyB))

	// Snapshot raw SQLite bytes of retained chain rows before cleanup.
	beforeChainRows := snapshotRawRowStrings(t, rawDB,
		`SELECT id, project_id, name, description, enabled, mode, scope, violation_rule, system_one_rule, system_one_refs, chain, on_uncertain, on_failed, on_failed_reasons, reject_reason, reject_remediation, revision, created_by, updated_by, created_at, updated_at FROM message_policies WHERE chain IS NOT NULL ORDER BY name ASC`)
	require.Len(t, beforeChainRows, 2)

	// First cleanup deletes exactly the two chain IS NULL rows.
	deleted, err := cs.DeleteLegacyMessagePolicies(ctx)
	require.NoError(t, err)
	require.Len(t, deleted, 2)
	assert.Equal(t, "legacy-enforce", deleted[0].Name)
	assert.Equal(t, legacyA.ID, deleted[0].PolicyID)
	assert.Equal(t, store.MessagePolicyModeEnforce, deleted[0].Mode)
	assert.True(t, deleted[0].Enabled)
	assert.Equal(t, "legacy-shadow-disabled", deleted[1].Name)
	assert.Equal(t, legacyB.ID, deleted[1].PolicyID)
	assert.Equal(t, store.MessagePolicyModeShadow, deleted[1].Mode)
	assert.False(t, deleted[1].Enabled)

	// Retained chain rows are byte-identical in raw SQLite storage.
	afterChainRows := snapshotRawRowStrings(t, rawDB,
		`SELECT id, project_id, name, description, enabled, mode, scope, violation_rule, system_one_rule, system_one_refs, chain, on_uncertain, on_failed, on_failed_reasons, reject_reason, reject_remediation, revision, created_by, updated_by, created_at, updated_at FROM message_policies WHERE chain IS NOT NULL ORDER BY name ASC`)
	assert.Equal(t, beforeChainRows, afterChainRows, "retained chain rows must be byte-identical after cleanup")

	// Zero chain IS NULL rows remain.
	remaining, err := cs.ListMessagePolicies(ctx, store.MessagePolicyFilter{ProjectID: projectID}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, remaining.Items, 2)
	for _, pol := range remaining.Items {
		assert.True(t, pol.HasChain())
	}

	// Verify 2 content-free MutationAudit rows exist.
	audits, total, err := cs.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyLegacyDeleted,
	})
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Len(t, audits, 2)
	for _, a := range audits {
		assert.Equal(t, "system", a.ActorPrincipalKind)
		assert.Equal(t, "hub:startup_migration", a.ActorPrincipalID)
		assert.Equal(t, "project", a.TargetType)
		assert.Equal(t, projectID, a.TargetID)
		assert.Empty(t, a.AfterSummary)

		// Strictly content-free: no rule text, no reject templates.
		for _, forbidden := range []string{
			"SECRET-RULE-TOKEN",
			"SECRET-S1-PROMPT",
			"SECRET-REJECT-REASON",
			"SECRET-REMEDIATION",
			"violation_rule",
			"system_one_rule",
			"reject_reason",
			"reject_remediation",
		} {
			assert.NotContains(t, a.BeforeSummary, forbidden)
		}

		var summary store.LegacyPolicyDeletion
		require.NoError(t, json.Unmarshal([]byte(a.BeforeSummary), &summary))
		assert.Equal(t, projectID, summary.ProjectID)
		assert.NotEmpty(t, summary.PolicyID)
		assert.NotEmpty(t, summary.Name)
	}

	// Second call is a clean no-op (zero writes, zero new audits).
	deleted2, err := cs.DeleteLegacyMessagePolicies(ctx)
	require.NoError(t, err)
	assert.Empty(t, deleted2)
	_, total2, err := cs.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyLegacyDeleted,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, total2)

	// No completion marker: a newly-inserted chain IS NULL row (e.g. written during
	// a temporary downgrade) is deleted and audited on the next startup.
	downgradeRow := sampleMessagePolicy(projectID, "legacy-written-on-downgrade")
	require.NoError(t, cs.CreateMessagePolicy(ctx, downgradeRow))

	deleted3, err := cs.DeleteLegacyMessagePolicies(ctx)
	require.NoError(t, err)
	require.Len(t, deleted3, 1)
	assert.Equal(t, downgradeRow.ID, deleted3[0].PolicyID)

	_, total3, err := cs.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyLegacyDeleted,
	})
	require.NoError(t, err)
	assert.Equal(t, 3, total3)
}

func TestDeleteLegacyMessagePolicies_PreCommitFaultRollbackAndRetry(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	mpStore := NewMessagePolicyStore(client)
	auditStore := NewMutationAuditStore(client)

	projectID := uuid.NewString()
	legacy := sampleMessagePolicy(projectID, "legacy-rollback")
	require.NoError(t, mpStore.CreateMessagePolicy(ctx, legacy))

	injected := errors.New("simulated pre-commit audit failure")
	mpStore.SetBeforeLegacyCleanupCommitHookForTest(func(context.Context) error { return injected })

	deleted, err := mpStore.DeleteLegacyMessagePolicies(ctx)
	require.ErrorIs(t, err, injected)
	assert.Empty(t, deleted)

	// Both the delete AND the audit insert rolled back atomically.
	got, err := mpStore.GetMessagePolicy(ctx, legacy.ID)
	require.NoError(t, err)
	assert.Equal(t, legacy.ID, got.ID)

	_, auditTotal, err := auditStore.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyLegacyDeleted,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, auditTotal, "audit insert must roll back with the transaction")

	// Clear fault and retry: succeeds cleanly with 1 delete and 1 audit.
	mpStore.SetBeforeLegacyCleanupCommitHookForTest(nil)
	deleted, err = mpStore.DeleteLegacyMessagePolicies(ctx)
	require.NoError(t, err)
	require.Len(t, deleted, 1)
	assert.Equal(t, legacy.ID, deleted[0].PolicyID)

	_, err = mpStore.GetMessagePolicy(ctx, legacy.ID)
	require.ErrorIs(t, err, store.ErrNotFound)

	_, auditTotal, err = auditStore.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyLegacyDeleted,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, auditTotal)
}

func TestDeleteLegacyMessagePolicies_ConcurrentPartitioning(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "concurrent-cleanup.db")
	cs1, _ := openFileBackedSQLiteComposite(t, dbPath)
	dsn := fmt.Sprintf("file:%s?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)", dbPath)
	client2, err := entc.OpenSQLite(dsn, entc.PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	cs2 := NewCompositeStore(client2)
	t.Cleanup(func() { _ = cs2.Close() })

	projectID := uuid.NewString()
	const legacyCount = 6
	seededIDs := make([]string, 0, legacyCount)
	for i := range legacyCount {
		pol := sampleMessagePolicy(projectID, fmt.Sprintf("legacy-conc-%d", i))
		require.NoError(t, cs1.CreateMessagePolicy(ctx, pol))
		seededIDs = append(seededIDs, pol.ID)
	}
	chainPol := sampleChainPolicy(projectID, "chain-survivor", false)
	require.NoError(t, cs1.CreateMessagePolicy(ctx, chainPol))

	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([][]store.LegacyPolicyDeletion, 2)
	errs := make([]error, 2)
	stores := []*CompositeStore{cs1, cs2}

	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx], errs[idx] = stores[idx].DeleteLegacyMessagePolicies(ctx)
		}(i)
	}
	close(start)
	wg.Wait()

	require.NoError(t, errs[0])
	require.NoError(t, errs[1])

	// Every seeded legacy row was deleted by exactly one caller.
	seen := make(map[string]int, legacyCount)
	for _, batch := range results {
		for _, d := range batch {
			seen[d.PolicyID]++
		}
	}
	assert.Len(t, seen, legacyCount)
	for _, id := range seededIDs {
		assert.Equal(t, 1, seen[id], "policy %s must be deleted by exactly one caller", id)
	}

	// Total audit count equals total deleted rows (no duplicate audits).
	_, auditTotal, err := cs1.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyLegacyDeleted,
	})
	require.NoError(t, err)
	assert.Equal(t, legacyCount, auditTotal)

	// Chain survivor untouched.
	got, err := cs1.GetMessagePolicy(ctx, chainPol.ID)
	require.NoError(t, err)
	assert.Equal(t, chainPol.ID, got.ID)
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
		`SELECT id, project_id, name, description, enabled, mode, scope, violation_rule, system_one_rule, system_one_refs, chain, on_uncertain, on_failed, on_failed_reasons, reject_reason, reject_remediation, revision, created_by, updated_by, created_at, updated_at FROM message_policies ORDER BY name ASC`)

	// First call: audits both chain rows and writes marker.
	activated, err := cs.AuditFlagFoldedMessagePolicies(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, activated)

	// Persisted experiments row and retained policy rows are byte-identical.
	afterExp := snapshotRawRowStrings(t, rawDB,
		`SELECT id, section, value, revision, updated_by, origin, create_time, update_time FROM hub_settings WHERE section = 'experiments'`)
	afterPolicies := snapshotRawRowStrings(t, rawDB,
		`SELECT id, project_id, name, description, enabled, mode, scope, violation_rule, system_one_rule, system_one_refs, chain, on_uncertain, on_failed, on_failed_reasons, reject_reason, reject_remediation, revision, created_by, updated_by, created_at, updated_at FROM message_policies ORDER BY name ASC`)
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

// TestDeleteLegacyMessagePolicies_ExactPredicateAndNoMarker is an AST guard
// pinning that DeleteLegacyMessagePolicies selects and deletes strictly by
// messagepolicy.ChainIsNil() (chain IS NULL), never widens the predicate to
// violation_rule / system_one_rule, and never checks a hub_settings completion
// marker.
func TestDeleteLegacyMessagePolicies_ExactPredicateAndNoMarker(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "message_policy_store.go", nil, 0)
	require.NoError(t, err)

	var fn *ast.FuncDecl
	for _, decl := range file.Decls {
		if fd, ok := decl.(*ast.FuncDecl); ok && fd.Name.Name == "DeleteLegacyMessagePolicies" {
			fn = fd
			break
		}
	}
	require.NotNil(t, fn, "DeleteLegacyMessagePolicies must exist in message_policy_store.go")

	chainIsNilCalls := 0
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); ok && id.Name == "messagepolicy" {
			switch sel.Sel.Name {
			case "ChainIsNil":
				chainIsNilCalls++
			case "ViolationRuleEQ", "ViolationRuleNEQ", "SystemOneRuleEQ", "SystemOneRuleNEQ", "ChainNotNil":
				t.Errorf("DeleteLegacyMessagePolicies must not filter on %s.%s (predicate must be strictly chain IS NULL)", id.Name, sel.Sel.Name)
			}
		}
		if sel.Sel.Name == "HubSetting" || sel.Sel.Name == "HubSettingsMessagePolicyFlagFoldSection" {
			t.Errorf("DeleteLegacyMessagePolicies must not use a hub_settings completion marker (%s)", sel.Sel.Name)
		}
		return true
	})

	// Expect ChainIsNil on both the SELECT query and the DELETE query.
	assert.GreaterOrEqual(t, chainIsNilCalls, 2, "expected messagepolicy.ChainIsNil() on both query and delete")
}
