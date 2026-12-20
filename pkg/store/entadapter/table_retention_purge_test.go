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
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/agentreincarnation"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/agentserviceaccountassignment"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/delegationedge"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/usagereservation"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestPurgeInactiveAgentServiceAccountAssignments(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	saStore := NewSAAssignmentStore(client)

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-30 * 24 * time.Hour)
	oldTime := cutoff.Add(-48 * time.Hour)
	recentTime := cutoff.Add(24 * time.Hour)

	// Project for agent rows.
	proj, err := client.Project.Create().
		SetName("sa-purge-proj").
		SetSlug("sa-purge-proj").
		Save(ctx)
	require.NoError(t, err)

	// 1. Eligible old inactive rows (sa_replaced, agent_hard_delete, purged soft-delete,
	//    settled reincarnation, and legacy deactivated_at IS NULL with old updated).
	eligible1, err := client.AgentServiceAccountAssignment.Create().
		SetAgentID(uuid.New().String()).
		SetServiceAccountID("sa-1").
		SetActive(false).
		SetDeactivationCause(string(store.EdgeDeactivationSAReplaced)).
		SetDeactivatedAt(oldTime.Add(-3 * time.Hour)).
		SetDeactivationOpID("op-1").
		SetUpdated(oldTime).
		Save(ctx)
	require.NoError(t, err)

	eligible2, err := client.AgentServiceAccountAssignment.Create().
		SetAgentID(uuid.New().String()).
		SetServiceAccountID("sa-2").
		SetActive(false).
		SetDeactivationCause(string(store.EdgeDeactivationAgentHardDelete)).
		SetDeactivatedAt(oldTime.Add(-2 * time.Hour)).
		SetDeactivationOpID("op-2").
		SetUpdated(oldTime).
		Save(ctx)
	require.NoError(t, err)

	// agent_soft_delete whose agent has already been purged (not in agents).
	eligiblePurgedSoftDelete, err := client.AgentServiceAccountAssignment.Create().
		SetAgentID(uuid.New().String()).
		SetServiceAccountID("sa-3").
		SetActive(false).
		SetDeactivationCause(string(store.EdgeDeactivationAgentSoftDelete)).
		SetDeactivatedAt(oldTime.Add(-1 * time.Hour)).
		SetDeactivationOpID("op-purged").
		SetUpdated(oldTime).
		Save(ctx)
	require.NoError(t, err)

	// reincarnate_replaced whose reincarnation is completed (terminal).
	completedReinc, err := client.AgentReincarnation.Create().
		SetAgentID(uuid.New().String()).
		SetFromGeneration(1).
		SetToGeneration(2).
		SetState(agentreincarnation.StateCompleted).
		Save(ctx)
	require.NoError(t, err)
	eligibleSettledReinc, err := client.AgentServiceAccountAssignment.Create().
		SetAgentID(completedReinc.AgentID).
		SetServiceAccountID("sa-4").
		SetActive(false).
		SetDeactivationCause(string(store.EdgeDeactivationReincarnateReplaced)).
		SetDeactivatedAt(oldTime).
		SetDeactivationOpID(completedReinc.ID.String()).
		SetUpdated(oldTime).
		Save(ctx)
	require.NoError(t, err)

	// Legacy row: active=false, deactivated_at IS NULL, updated < cutoff.
	eligibleLegacyNullDeactivatedAt, err := client.AgentServiceAccountAssignment.Create().
		SetAgentID(uuid.New().String()).
		SetServiceAccountID("sa-5").
		SetActive(false).
		SetUpdated(oldTime).
		Save(ctx)
	require.NoError(t, err)

	// 2. Protected rows that MUST NOT be deleted:
	// (a) Active row (even if old).
	protectedActive, err := client.AgentServiceAccountAssignment.Create().
		SetAgentID(uuid.New().String()).
		SetServiceAccountID("sa-active").
		SetActive(true).
		SetUpdated(oldTime).
		Save(ctx)
	require.NoError(t, err)

	// (b) Recent inactive row (deactivated_at >= cutoff).
	protectedRecent, err := client.AgentServiceAccountAssignment.Create().
		SetAgentID(uuid.New().String()).
		SetServiceAccountID("sa-recent").
		SetActive(false).
		SetDeactivationCause(string(store.EdgeDeactivationSAReplaced)).
		SetDeactivatedAt(recentTime).
		SetDeactivationOpID("op-recent").
		SetUpdated(recentTime).
		Save(ctx)
	require.NoError(t, err)

	// (c) agent_soft_delete row for a live soft-deleted agent with matching soft_delete_op_id.
	softDelOpID := "soft-del-op-live"
	softDelAgent, err := client.Agent.Create().
		SetSlug("soft-del-sa-agent").
		SetName("soft-del-sa-agent").
		SetProjectID(proj.ID).
		SetDeletedAt(oldTime).
		SetSoftDeleteOpID(softDelOpID).
		Save(ctx)
	require.NoError(t, err)
	protectedSoftDelete, err := client.AgentServiceAccountAssignment.Create().
		SetAgentID(softDelAgent.ID.String()).
		SetServiceAccountID("sa-soft-del").
		SetActive(false).
		SetDeactivationCause(string(store.EdgeDeactivationAgentSoftDelete)).
		SetDeactivatedAt(oldTime).
		SetDeactivationOpID(softDelOpID).
		SetUpdated(oldTime).
		Save(ctx)
	require.NoError(t, err)

	// (d) reincarnate_replaced row for an in-flight (non-terminal) reincarnation.
	inflightReinc, err := client.AgentReincarnation.Create().
		SetAgentID(uuid.New().String()).
		SetFromGeneration(1).
		SetToGeneration(2).
		SetState(agentreincarnation.StateProvisioning).
		Save(ctx)
	require.NoError(t, err)
	protectedInflightReinc, err := client.AgentServiceAccountAssignment.Create().
		SetAgentID(inflightReinc.AgentID).
		SetServiceAccountID("sa-reinc-inflight").
		SetActive(false).
		SetDeactivationCause(string(store.EdgeDeactivationReincarnateReplaced)).
		SetDeactivatedAt(oldTime).
		SetDeactivationOpID(inflightReinc.ID.String()).
		SetUpdated(oldTime).
		Save(ctx)
	require.NoError(t, err)

	// Invalid batchSize rejected.
	_, err = saStore.PurgeInactiveAgentServiceAccountAssignments(ctx, cutoff, 0)
	require.ErrorIs(t, err, store.ErrInvalidInput)

	// Bounded batches: 5 eligible rows, batchSize 2 -> 2, 2, 1, 0.
	n1, err := saStore.PurgeInactiveAgentServiceAccountAssignments(ctx, cutoff, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(2), n1)

	n2, err := saStore.PurgeInactiveAgentServiceAccountAssignments(ctx, cutoff, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(2), n2)

	n3, err := saStore.PurgeInactiveAgentServiceAccountAssignments(ctx, cutoff, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n3)

	n4, err := saStore.PurgeInactiveAgentServiceAccountAssignments(ctx, cutoff, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(0), n4)

	// Verify eligible rows were deleted and protected rows survived.
	remaining, err := client.AgentServiceAccountAssignment.Query().
		Order(agentserviceaccountassignment.ByID()).
		All(ctx)
	require.NoError(t, err)

	remainingIDs := make(map[uuid.UUID]bool, len(remaining))
	for _, r := range remaining {
		remainingIDs[r.ID] = true
	}
	assert.False(t, remainingIDs[eligible1.ID])
	assert.False(t, remainingIDs[eligible2.ID])
	assert.False(t, remainingIDs[eligiblePurgedSoftDelete.ID])
	assert.False(t, remainingIDs[eligibleSettledReinc.ID])
	assert.False(t, remainingIDs[eligibleLegacyNullDeactivatedAt.ID])

	assert.True(t, remainingIDs[protectedActive.ID], "active SA assignment must be preserved")
	assert.True(t, remainingIDs[protectedRecent.ID], "recent inactive SA assignment must be preserved")
	assert.True(t, remainingIDs[protectedSoftDelete.ID], "soft-deleted agent SA assignment must be preserved")
	assert.True(t, remainingIDs[protectedInflightReinc.ID], "in-flight reincarnation SA assignment must be preserved")
}

func TestPurgeReleasedUsageReservations_AndDeleteLimitDefinition(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	qs := NewQuotaStore(client)

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-7 * 24 * time.Hour)
	oldTime := cutoff.Add(-48 * time.Hour)
	recentTime := cutoff.Add(24 * time.Hour)

	def, err := qs.CreateLimitDefinition(ctx, &store.LimitDefinition{
		Name:         "test_limit_purge",
		ResourceType: "agent",
		Unit:         "count",
	})
	require.NoError(t, err)
	defUID, err := uuid.Parse(def.ID)
	require.NoError(t, err)

	// 3 eligible old released reservations.
	var eligibleIDs []uuid.UUID
	for i := 0; i < 3; i++ {
		r, err := client.UsageReservation.Create().
			SetLimitDefinitionID(defUID).
			SetSubjectID("subj-1").
			SetScopeType(usagereservation.ScopeTypeProject).
			SetScopeID("proj-1").
			SetResourceID(uuid.New().String()).
			SetCreatedAt(oldTime.Add(-time.Hour)).
			SetReleasedAt(oldTime.Add(time.Duration(i) * time.Minute)).
			Save(ctx)
		require.NoError(t, err)
		eligibleIDs = append(eligibleIDs, r.ID)
	}

	// Protected: recent released reservation.
	recentReleased, err := client.UsageReservation.Create().
		SetLimitDefinitionID(defUID).
		SetSubjectID("subj-1").
		SetScopeType(usagereservation.ScopeTypeProject).
		SetScopeID("proj-1").
		SetResourceID(uuid.New().String()).
		SetCreatedAt(oldTime).
		SetReleasedAt(recentTime).
		Save(ctx)
	require.NoError(t, err)

	// Protected: active (unreleased) reservation, even if created_at is old.
	activeRes, err := client.UsageReservation.Create().
		SetLimitDefinitionID(defUID).
		SetSubjectID("subj-1").
		SetScopeType(usagereservation.ScopeTypeProject).
		SetScopeID("proj-1").
		SetResourceID(uuid.New().String()).
		SetCreatedAt(oldTime).
		Save(ctx)
	require.NoError(t, err)

	// Invalid batchSize rejected.
	_, err = qs.PurgeReleasedUsageReservations(ctx, cutoff, 0)
	require.ErrorIs(t, err, store.ErrInvalidInput)

	// Bounded batches: 3 eligible rows, batchSize 2 -> 2, 1, 0.
	n1, err := qs.PurgeReleasedUsageReservations(ctx, cutoff, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(2), n1)

	n2, err := qs.PurgeReleasedUsageReservations(ctx, cutoff, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n2)

	n3, err := qs.PurgeReleasedUsageReservations(ctx, cutoff, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(0), n3)

	remaining, err := client.UsageReservation.Query().All(ctx)
	require.NoError(t, err)
	remainingIDs := make(map[uuid.UUID]bool, len(remaining))
	for _, r := range remaining {
		remainingIDs[r.ID] = true
	}
	for _, id := range eligibleIDs {
		assert.False(t, remainingIDs[id])
	}
	assert.True(t, remainingIDs[recentReleased.ID], "recent released reservation must be preserved")
	assert.True(t, remainingIDs[activeRes.ID], "active unreleased reservation must be preserved")

	// DeleteLimitDefinition must fail while an active reservation exists.
	err = qs.DeleteLimitDefinition(ctx, def.ID)
	require.Error(t, err, "DeleteLimitDefinition must not delete a definition with active reservations")

	// Release the active reservation so only released reservations remain.
	require.NoError(t, qs.ReleaseReservationByID(ctx, activeRes.ID.String()))

	// DeleteLimitDefinition must now succeed, pre-deleting the released rows.
	require.NoError(t, qs.DeleteLimitDefinition(ctx, def.ID))

	// Confirm the definition and its released reservations are gone.
	_, err = qs.GetLimitDefinition(ctx, def.ID)
	require.ErrorIs(t, err, store.ErrNotFound)

	leftover, err := client.UsageReservation.Query().
		Where(usagereservation.LimitDefinitionIDEQ(defUID)).
		Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, leftover)
}

func TestPurgeConvertedAgentSessionMetrics(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	smStore := NewAgentSessionMetricsStore(client)

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	cutoff := now.AddDate(0, 0, -90)
	oldStart := cutoff.Add(-48 * time.Hour)
	recentStart := cutoff.Add(24 * time.Hour)
	convertedAt := now.Add(-1 * time.Hour)

	projID := uuid.New().String()

	// 3 eligible rows: converted_at IS NOT NULL and started_at < cutoff.
	var eligibleIDs []uuid.UUID
	for i := 0; i < 3; i++ {
		m, err := client.AgentSessionMetrics.Create().
			SetAgentID(uuid.New().String()).
			SetProjectID(projID).
			SetSessionID("sess-old-" + uuid.New().String()).
			SetStartedAt(oldStart.Add(time.Duration(i) * time.Minute)).
			SetConvertedAt(convertedAt).
			Save(ctx)
		require.NoError(t, err)
		eligibleIDs = append(eligibleIDs, m.ID)
	}

	// Protected: old row with converted_at IS NULL (must never be deleted before backfill).
	unconvertedOld, err := client.AgentSessionMetrics.Create().
		SetAgentID(uuid.New().String()).
		SetProjectID(projID).
		SetSessionID("sess-unconverted").
		SetStartedAt(oldStart).
		Save(ctx)
	require.NoError(t, err)

	// Protected: recent converted row (started_at >= cutoff), even though agent does not exist.
	recentConverted, err := client.AgentSessionMetrics.Create().
		SetAgentID(uuid.New().String()).
		SetProjectID(projID).
		SetSessionID("sess-recent").
		SetStartedAt(recentStart).
		SetConvertedAt(convertedAt).
		Save(ctx)
	require.NoError(t, err)

	// Invalid batchSize rejected.
	_, err = smStore.PurgeConvertedAgentSessionMetrics(ctx, cutoff, 0)
	require.ErrorIs(t, err, store.ErrInvalidInput)

	// Bounded batches: 3 eligible rows, batchSize 2 -> 2, 1, 0.
	n1, err := smStore.PurgeConvertedAgentSessionMetrics(ctx, cutoff, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(2), n1)

	n2, err := smStore.PurgeConvertedAgentSessionMetrics(ctx, cutoff, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n2)

	n3, err := smStore.PurgeConvertedAgentSessionMetrics(ctx, cutoff, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(0), n3)

	remaining, err := client.AgentSessionMetrics.Query().All(ctx)
	require.NoError(t, err)
	remainingIDs := make(map[uuid.UUID]bool, len(remaining))
	for _, r := range remaining {
		remainingIDs[r.ID] = true
	}
	for _, id := range eligibleIDs {
		assert.False(t, remainingIDs[id])
	}
	assert.True(t, remainingIDs[unconvertedOld.ID], "unconverted session metrics must be preserved")
	assert.True(t, remainingIDs[recentConverted.ID], "recent converted session metrics must be preserved")
}

func TestPurgeInactiveDelegationEdges_LeafPruningAndDescendantBridge(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	edgeStore := NewDelegationEdgeStore(client)

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-30 * 24 * time.Hour)
	oldTime := cutoff.Add(-48 * time.Hour)
	recentTime := cutoff.Add(24 * time.Hour)

	proj, err := client.Project.Create().
		SetName("edge-purge-proj").
		SetSlug("edge-purge-proj").
		Save(ctx)
	require.NoError(t, err)

	userID := uuid.New().String()

	// Chain: User U -> Agent A (hard-deleted, inactive edge) -> Agent B (live, active edge).
	// U -> A MUST be preserved because A still has outgoing edge A -> B, and
	// ListDelegationDescendants(U) must still reach B!
	agentAID := uuid.New().String() // not in agents table (hard-deleted)
	agentB, err := client.Agent.Create().
		SetSlug("grandchild-b").
		SetName("grandchild-b").
		SetProjectID(proj.ID).
		Save(ctx)
	require.NoError(t, err)

	bridgeEdgeUA, err := client.DelegationEdge.Create().
		SetDelegatorType(delegationedge.DelegatorTypeUser).
		SetDelegatorID(userID).
		SetDelegateType(delegationedge.DelegateTypeAgent).
		SetDelegateID(agentAID).
		SetScopeType(delegationedge.ScopeTypeProject).
		SetScopeID(proj.ID.String()).
		SetRole("full").
		SetActive(false).
		SetDeactivationCause(string(store.EdgeDeactivationAgentHardDelete)).
		SetDeactivatedAt(oldTime).
		SetDeactivationOpID("op-hard-del-a").
		SetUpdated(oldTime).
		Save(ctx)
	require.NoError(t, err)

	activeEdgeAB, err := client.DelegationEdge.Create().
		SetDelegatorType(delegationedge.DelegatorTypeAgent).
		SetDelegatorID(agentAID).
		SetDelegateType(delegationedge.DelegateTypeAgent).
		SetDelegateID(agentB.ID.String()).
		SetScopeType(delegationedge.ScopeTypeProject).
		SetScopeID(proj.ID.String()).
		SetRole("full").
		SetActive(true).
		SetUpdated(oldTime).
		Save(ctx)
	require.NoError(t, err)

	// Protected: inactive edge whose delegate still exists in agents (soft-deleted).
	softDelAgent, err := client.Agent.Create().
		SetSlug("soft-del-edge-agent").
		SetName("soft-del-edge-agent").
		SetProjectID(proj.ID).
		SetDeletedAt(oldTime).
		Save(ctx)
	require.NoError(t, err)
	protectedSoftDelEdge, err := client.DelegationEdge.Create().
		SetDelegatorType(delegationedge.DelegatorTypeUser).
		SetDelegatorID(userID).
		SetDelegateType(delegationedge.DelegateTypeAgent).
		SetDelegateID(softDelAgent.ID.String()).
		SetScopeType(delegationedge.ScopeTypeProject).
		SetScopeID(proj.ID.String()).
		SetRole("full").
		SetActive(false).
		SetDeactivationCause(string(store.EdgeDeactivationAgentSoftDelete)).
		SetDeactivatedAt(oldTime).
		SetDeactivationOpID("op-soft").
		SetUpdated(oldTime).
		Save(ctx)
	require.NoError(t, err)

	// Protected: inactive leaf edge referenced by delegation_adoptions (original_edge_id).
	adoptedOrigEdge, err := client.DelegationEdge.Create().
		SetDelegatorType(delegationedge.DelegatorTypeUser).
		SetDelegatorID(userID).
		SetDelegateType(delegationedge.DelegateTypeAgent).
		SetDelegateID(uuid.New().String()).
		SetScopeType(delegationedge.ScopeTypeProject).
		SetScopeID(proj.ID.String()).
		SetRole("full").
		SetActive(false).
		SetDeactivationCause(string(store.EdgeDeactivationProvenanceAdopted)).
		SetDeactivatedAt(oldTime).
		SetDeactivationOpID("op-adopt").
		SetUpdated(oldTime).
		Save(ctx)
	require.NoError(t, err)
	origEdgeIDStr := adoptedOrigEdge.ID.String()
	_, err = client.DelegationAdoption.Create().
		SetCohortID("cohort-1").
		SetOrigin("boot_migration").
		SetOriginalEdgeID(origEdgeIDStr).
		SetStatus("adopted").
		Save(ctx)
	require.NoError(t, err)

	// Protected: recent inactive leaf edge.
	protectedRecentEdge, err := client.DelegationEdge.Create().
		SetDelegatorType(delegationedge.DelegatorTypeUser).
		SetDelegatorID(userID).
		SetDelegateType(delegationedge.DelegateTypeAgent).
		SetDelegateID(uuid.New().String()).
		SetScopeType(delegationedge.ScopeTypeProject).
		SetScopeID(proj.ID.String()).
		SetRole("full").
		SetActive(false).
		SetDeactivationCause(string(store.EdgeDeactivationAgentHardDelete)).
		SetDeactivatedAt(recentTime).
		SetDeactivationOpID("op-recent").
		SetUpdated(recentTime).
		Save(ctx)
	require.NoError(t, err)

	// Eligible terminal leaf edges: 2 old deactivated + 1 legacy (deactivated_at IS NULL, updated < cutoff).
	leaf1, err := client.DelegationEdge.Create().
		SetDelegatorType(delegationedge.DelegatorTypeUser).
		SetDelegatorID(userID).
		SetDelegateType(delegationedge.DelegateTypeAgent).
		SetDelegateID(uuid.New().String()).
		SetScopeType(delegationedge.ScopeTypeProject).
		SetScopeID(proj.ID.String()).
		SetRole("full").
		SetActive(false).
		SetDeactivationCause(string(store.EdgeDeactivationAgentHardDelete)).
		SetDeactivatedAt(oldTime.Add(-2 * time.Hour)).
		SetDeactivationOpID("op-leaf-1").
		SetUpdated(oldTime).
		Save(ctx)
	require.NoError(t, err)

	leaf2, err := client.DelegationEdge.Create().
		SetDelegatorType(delegationedge.DelegatorTypeUser).
		SetDelegatorID(userID).
		SetDelegateType(delegationedge.DelegateTypeAgent).
		SetDelegateID(uuid.New().String()).
		SetScopeType(delegationedge.ScopeTypeProject).
		SetScopeID(proj.ID.String()).
		SetRole("full").
		SetActive(false).
		SetDeactivationCause(string(store.EdgeDeactivationScopeReissueReplaced)).
		SetDeactivatedAt(oldTime.Add(-1 * time.Hour)).
		SetDeactivationOpID("op-leaf-2").
		SetUpdated(oldTime).
		Save(ctx)
	require.NoError(t, err)

	leafLegacyNull, err := client.DelegationEdge.Create().
		SetDelegatorType(delegationedge.DelegatorTypeUser).
		SetDelegatorID(userID).
		SetDelegateType(delegationedge.DelegateTypeAgent).
		SetDelegateID(uuid.New().String()).
		SetScopeType(delegationedge.ScopeTypeProject).
		SetScopeID(proj.ID.String()).
		SetRole("full").
		SetActive(false).
		SetUpdated(oldTime).
		Save(ctx)
	require.NoError(t, err)

	// Invalid batchSize rejected.
	_, err = edgeStore.PurgeInactiveDelegationEdges(ctx, cutoff, 0)
	require.ErrorIs(t, err, store.ErrInvalidInput)

	// Bounded batches: 3 eligible leaves, batchSize 2 -> 2, 1, 0.
	n1, err := edgeStore.PurgeInactiveDelegationEdges(ctx, cutoff, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(2), n1)

	n2, err := edgeStore.PurgeInactiveDelegationEdges(ctx, cutoff, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n2)

	n3, err := edgeStore.PurgeInactiveDelegationEdges(ctx, cutoff, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(0), n3)

	// CRITICAL: ListDelegationDescendants(U) must still find live grandchild B
	// through the preserved inactive bridge edge U -> A!
	desc, err := edgeStore.ListDelegationDescendants(ctx, store.DescendantQuery{
		RootType:  "user",
		RootID:    userID,
		ProjectID: proj.ID.String(),
	})
	require.NoError(t, err)
	require.Len(t, desc.Agents, 1)
	assert.Equal(t, agentB.ID.String(), desc.Agents[0].AgentID)

	// Verify exact remaining set.
	remaining, err := client.DelegationEdge.Query().All(ctx)
	require.NoError(t, err)
	remainingIDs := make(map[uuid.UUID]bool, len(remaining))
	for _, r := range remaining {
		remainingIDs[r.ID] = true
	}
	assert.False(t, remainingIDs[leaf1.ID])
	assert.False(t, remainingIDs[leaf2.ID])
	assert.False(t, remainingIDs[leafLegacyNull.ID])

	assert.True(t, remainingIDs[bridgeEdgeUA.ID], "bridge edge U -> A must be preserved while A -> B exists")
	assert.True(t, remainingIDs[activeEdgeAB.ID], "active edge A -> B must be preserved")
	assert.True(t, remainingIDs[protectedSoftDelEdge.ID], "edge for existing soft-deleted agent must be preserved")
	assert.True(t, remainingIDs[adoptedOrigEdge.ID], "edge referenced by delegation_adoptions must be preserved")
	assert.True(t, remainingIDs[protectedRecentEdge.ID], "recent inactive edge must be preserved")

	// Now hard-delete B and deactivate A -> B past cutoff, and confirm bottom-up
	// leaf pruning deletes A -> B on pass 1 and U -> A on pass 2!
	require.NoError(t, client.Agent.DeleteOneID(agentB.ID).Exec(ctx))
	_, err = client.DelegationEdge.UpdateOneID(activeEdgeAB.ID).
		SetActive(false).
		SetDeactivationCause(string(store.EdgeDeactivationAgentHardDelete)).
		SetDeactivatedAt(oldTime).
		SetDeactivationOpID("op-hard-del-b").
		SetUpdated(oldTime).
		Save(ctx)
	require.NoError(t, err)

	pass1, err := edgeStore.PurgeInactiveDelegationEdges(ctx, cutoff, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(1), pass1, "pass 1 should prune leaf A -> B")

	pass2, err := edgeStore.PurgeInactiveDelegationEdges(ctx, cutoff, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(1), pass2, "pass 2 should prune newly-leaf U -> A")

	pass3, err := edgeStore.PurgeInactiveDelegationEdges(ctx, cutoff, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(0), pass3)
}
