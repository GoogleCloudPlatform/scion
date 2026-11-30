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
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

// PostgreSQL variants of the R-C/R-F startup cleanup and flag-fold activation
// tests, exercising pg_advisory_xact_lock and SELECT ... FOR UPDATE under real
// Postgres concurrency. Always compiled; skipped unless built with
// `-tags integration` and SCION_TEST_POSTGRES_URL is set, as in CI's Postgres
// entadapter job:
//
//	SCION_TEST_POSTGRES_URL='postgres://user:pass@host:5432/postgres?sslmode=disable' \
//	  go test -tags integration -run '(DeleteLegacyMessagePolicies|AuditFlagFoldedMessagePolicies).*_Postgres' ./pkg/store/entadapter/

func newPostgresLegacyCleanupStores(t *testing.T) (*CompositeStore, *CompositeStore) {
	t.Helper()
	if !enttest.Active() {
		t.Skip("requires -tags integration and SCION_TEST_POSTGRES_URL")
	}
	client := enttest.NewClient(t)
	cs1 := NewCompositeStore(client)
	cs2 := NewCompositeStore(client)
	// Confirm we are actually running on the Postgres dialect with row locks enabled.
	require.True(t, cs1.MessagePolicyStore.usesRowLocks(), "expected Postgres dialect with usesRowLocks() == true")
	return cs1, cs2
}

func TestDeleteLegacyMessagePolicies_ConcurrentPartitioning_Postgres(t *testing.T) {
	cs1, cs2 := newPostgresLegacyCleanupStores(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	projectID := uuid.New().String()
	const legacyCount = 6
	wantIDs := make([]string, 0, legacyCount)
	for i := 0; i < legacyCount; i++ {
		p := sampleMessagePolicy(projectID, fmt.Sprintf("pg-legacy-%02d", i))
		require.NoError(t, cs1.CreateMessagePolicy(ctx, p))
		wantIDs = append(wantIDs, p.ID)
	}
	sort.Strings(wantIDs)

	chainSurvivor := sampleChainPolicy(projectID, "pg-chain-survivor", true)
	require.NoError(t, cs1.CreateMessagePolicy(ctx, chainSurvivor))
	beforeSurvivor, err := cs1.GetMessagePolicy(ctx, chainSurvivor.ID)
	require.NoError(t, err)
	beforeJSON, err := json.Marshal(beforeSurvivor)
	require.NoError(t, err)

	var (
		wg            sync.WaitGroup
		res1, res2    []store.LegacyPolicyDeletion
		err1, err2    error
		startTogether = make(chan struct{})
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-startTogether
		res1, err1 = cs1.DeleteLegacyMessagePolicies(ctx)
	}()
	go func() {
		defer wg.Done()
		<-startTogether
		res2, err2 = cs2.DeleteLegacyMessagePolicies(ctx)
	}()
	close(startTogether)
	wg.Wait()

	require.NoError(t, err1)
	require.NoError(t, err2)

	// Disjoint partitioning: every legacy row is claimed and deleted exactly once.
	seen := make(map[string]int, legacyCount)
	gotIDs := make([]string, 0, len(res1)+len(res2))
	for _, d := range append(res1, res2...) {
		seen[d.PolicyID]++
		gotIDs = append(gotIDs, d.PolicyID)
	}
	sort.Strings(gotIDs)
	assert.Equal(t, wantIDs, gotIDs)
	for id, cnt := range seen {
		assert.Equal(t, 1, cnt, "legacy row %s deleted %d times", id, cnt)
	}

	// Exactly one content-free audit per deleted legacy row.
	audits, total, err := cs1.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyLegacyDeleted,
		TargetID:     projectID,
	})
	require.NoError(t, err)
	assert.Equal(t, legacyCount, total)
	require.Len(t, audits, legacyCount)
	for _, a := range audits {
		assert.NotContains(t, a.BeforeSummary, "violation_rule")
		assert.NotContains(t, a.BeforeSummary, "system_one_rule")
	}

	// Retained chain survivor is untouched.
	afterSurvivor, err := cs1.GetMessagePolicy(ctx, chainSurvivor.ID)
	require.NoError(t, err)
	afterJSON, err := json.Marshal(afterSurvivor)
	require.NoError(t, err)
	assert.Equal(t, string(beforeJSON), string(afterJSON))
}

func TestDeleteLegacyMessagePolicies_PreCommitFaultRollbackAndRetry_Postgres(t *testing.T) {
	cs, _ := newPostgresLegacyCleanupStores(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	projectID := uuid.New().String()
	leg1 := sampleMessagePolicy(projectID, "pg-fault-leg-1")
	leg2 := sampleMessagePolicy(projectID, "pg-fault-leg-2")
	chainRow := sampleChainPolicy(projectID, "pg-fault-chain", true)
	require.NoError(t, cs.CreateMessagePolicy(ctx, leg1))
	require.NoError(t, cs.CreateMessagePolicy(ctx, leg2))
	require.NoError(t, cs.CreateMessagePolicy(ctx, chainRow))

	injected := errors.New("injected postgres pre-commit legacy cleanup fault")
	cs.SetBeforeLegacyCleanupCommitHookForTest(func(context.Context) error { return injected })
	_, err := cs.DeleteLegacyMessagePolicies(ctx)
	require.Error(t, err)
	assert.ErrorContains(t, err, injected.Error())

	// Both legacy rows remain and zero audits were committed.
	_, err = cs.GetMessagePolicy(ctx, leg1.ID)
	require.NoError(t, err)
	_, err = cs.GetMessagePolicy(ctx, leg2.ID)
	require.NoError(t, err)
	_, total, err := cs.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyLegacyDeleted,
		TargetID:     projectID,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, total)

	// Clear fault -> retry succeeds atomically.
	cs.SetBeforeLegacyCleanupCommitHookForTest(nil)
	deleted, err := cs.DeleteLegacyMessagePolicies(ctx)
	require.NoError(t, err)
	assert.Len(t, deleted, 2)

	_, total, err = cs.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyLegacyDeleted,
		TargetID:     projectID,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, total)
	_, err = cs.GetMessagePolicy(ctx, chainRow.ID)
	require.NoError(t, err)
}

func TestAuditFlagFoldedMessagePolicies_PreCommitFaultRollbackAndRetry_Postgres(t *testing.T) {
	cs, _ := newPostgresLegacyCleanupStores(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	projectID := uuid.New().String()
	expPayload := json.RawMessage(`{"overrides":{"hub.message_policies":true,"hub.message_policy_chains":false}}`)
	_, err := cs.UpsertHubSetting(ctx, "experiments", expPayload, "admin", 0, "managed")
	require.NoError(t, err)

	c1 := sampleChainPolicy(projectID, "pg-act-fault-1", true)
	c2 := sampleChainPolicy(projectID, "pg-act-fault-2", false)
	require.NoError(t, cs.CreateMessagePolicy(ctx, c1))
	require.NoError(t, cs.CreateMessagePolicy(ctx, c2))

	injected := errors.New("injected postgres pre-commit activation audit fault")
	cs.SetBeforeActivationAuditCommitHookForTest(func(context.Context) error { return injected })
	_, err = cs.AuditFlagFoldedMessagePolicies(ctx)
	require.Error(t, err)
	assert.ErrorContains(t, err, injected.Error())

	// Neither audits nor marker were committed.
	_, total, err := cs.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyFlagFoldActivated,
		TargetID:     projectID,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, total)
	_, err = cs.GetHubSetting(ctx, store.HubSettingsMessagePolicyFlagFoldSection)
	require.ErrorIs(t, err, store.ErrNotFound)

	// Clear fault -> retry writes 2 audits + 1 marker and leaves experiments untouched.
	cs.SetBeforeActivationAuditCommitHookForTest(nil)
	activated, err := cs.AuditFlagFoldedMessagePolicies(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, activated)

	_, total, err = cs.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyFlagFoldActivated,
		TargetID:     projectID,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, total)
	_, err = cs.GetHubSetting(ctx, store.HubSettingsMessagePolicyFlagFoldSection)
	require.NoError(t, err)

	expAfter, err := cs.GetHubSetting(ctx, "experiments")
	require.NoError(t, err)
	assert.JSONEq(t, string(expPayload), string(expAfter.Value))
}

func TestAuditFlagFoldedMessagePolicies_ConcurrentRace_Postgres(t *testing.T) {
	cs1, cs2 := newPostgresLegacyCleanupStores(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	projectID := uuid.New().String()
	expPayload := json.RawMessage(`{"overrides":{"hub.message_policies":true,"hub.message_policy_chains":false}}`)
	_, err := cs1.UpsertHubSetting(ctx, "experiments", expPayload, "admin", 0, "managed")
	require.NoError(t, err)

	const chainCount = 4
	for i := 0; i < chainCount; i++ {
		c := sampleChainPolicy(projectID, fmt.Sprintf("pg-race-chain-%02d", i), i%2 == 0)
		require.NoError(t, cs1.CreateMessagePolicy(ctx, c))
	}

	var (
		wg            sync.WaitGroup
		n1, n2        int
		err1, err2    error
		startTogether = make(chan struct{})
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-startTogether
		n1, err1 = cs1.AuditFlagFoldedMessagePolicies(ctx)
	}()
	go func() {
		defer wg.Done()
		<-startTogether
		n2, err2 = cs2.AuditFlagFoldedMessagePolicies(ctx)
	}()
	close(startTogether)
	wg.Wait()

	require.NoError(t, err1)
	require.NoError(t, err2)
	assert.Equal(t, chainCount, n1+n2, "exactly one caller activates all %d rows and the second sees the marker", chainCount)
	assert.True(t, (n1 == chainCount && n2 == 0) || (n1 == 0 && n2 == chainCount),
		"expected (N, 0) or (0, N), got (%d, %d)", n1, n2)

	_, total, err := cs1.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyFlagFoldActivated,
		TargetID:     projectID,
	})
	require.NoError(t, err)
	assert.Equal(t, chainCount, total)

	_, err = cs1.GetHubSetting(ctx, store.HubSettingsMessagePolicyFlagFoldSection)
	require.NoError(t, err)

	expAfter, err := cs1.GetHubSetting(ctx, "experiments")
	require.NoError(t, err)
	assert.JSONEq(t, string(expPayload), string(expAfter.Value))
}
