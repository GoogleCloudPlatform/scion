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
	"errors"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func seedGroupMemberLimit(t *testing.T, ctx context.Context, cs *CompositeStore) *store.LimitDefinition {
	t.Helper()
	ld, err := cs.CreateLimitDefinition(ctx, &store.LimitDefinition{
		Name:         store.LimitMaxMembersPerGroup,
		ResourceType: "group",
		Unit:         "count",
		DefaultValue: 5,
		System:       true,
	})
	require.NoError(t, err)
	return ld
}

func TestGroupScopeUsageReservation_InsertAndRead(t *testing.T) {
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	ctx := context.Background()

	ld := seedGroupMemberLimit(t, ctx, cs)

	groupID := uuid.NewString()
	resourceID := groupID + ":user:" + uuid.NewString()
	created, err := cs.CreateUsageReservation(ctx, &store.UsageReservation{
		LimitDefinitionID: ld.ID,
		SubjectID:         groupID,
		ScopeType:         store.QuotaScopeGroup,
		ScopeID:           groupID,
		ResourceID:        resourceID,
		Reserved:          1,
	})
	require.NoError(t, err)
	assert.Equal(t, store.QuotaScopeGroup, created.ScopeType)
	assert.Equal(t, groupID, created.ScopeID)
	assert.Nil(t, created.ReleasedAt)

	got, err := cs.GetActiveReservation(ctx, ld.ID, resourceID)
	require.NoError(t, err)
	assert.Equal(t, created.ID, got.ID)
	assert.Equal(t, store.QuotaScopeGroup, got.ScopeType)

	count, err := cs.CountActiveReservations(ctx, ld.ID, groupID, store.QuotaScopeGroup, groupID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), count)

	byScope, err := cs.CountActiveReservationsByScope(ctx, ld.ID, store.QuotaScopeGroup)
	require.NoError(t, err)
	assert.Equal(t, map[string]int64{groupID: 1}, byScope)

	listed, err := cs.ListActiveReservationsByScopeType(ctx, ld.ID, store.QuotaScopeGroup)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, created.ID, listed[0].ID)
}

func TestDeleteGroup_ReleasesOnlyDeletedGroupReservations(t *testing.T) {
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	ctx := context.Background()

	groupLimit := seedGroupMemberLimit(t, ctx, cs)
	brokerLimit, err := cs.CreateLimitDefinition(ctx, &store.LimitDefinition{
		Name:         store.LimitMaxAgentsPerBroker,
		ResourceType: "agent",
		Unit:         "count",
		DefaultValue: 10,
		System:       true,
	})
	require.NoError(t, err)
	projectLimit, err := cs.CreateLimitDefinition(ctx, &store.LimitDefinition{
		Name:         store.LimitMaxAgentsPerProject,
		ResourceType: "agent",
		Unit:         "count",
		DefaultValue: 10,
		System:       true,
	})
	require.NoError(t, err)
	systemLimit, err := cs.CreateLimitDefinition(ctx, &store.LimitDefinition{
		Name:         "test_system_limit",
		ResourceType: "system",
		Unit:         "count",
		DefaultValue: 10,
		System:       true,
	})
	require.NoError(t, err)

	parent := &store.Group{ID: uuid.NewString(), Name: "Parent", Slug: "parent-del-res"}
	require.NoError(t, cs.CreateGroup(ctx, parent))
	target := &store.Group{ID: uuid.NewString(), Name: "Target", Slug: "target-del-res", ParentID: parent.ID}
	require.NoError(t, cs.CreateGroup(ctx, target))
	sibling := &store.Group{ID: uuid.NewString(), Name: "Sibling", Slug: "sibling-del-res", ParentID: parent.ID}
	require.NoError(t, cs.CreateGroup(ctx, sibling))
	other := &store.Group{ID: uuid.NewString(), Name: "Other", Slug: "other-del-res"}
	require.NoError(t, cs.CreateGroup(ctx, other))

	// Reservations in target's own scope (must be released on DeleteGroup(target)).
	targetMemberRes1 := target.ID + ":user:" + uuid.NewString()
	targetMemberRes2 := target.ID + ":agent:" + uuid.NewString()
	for _, resID := range []string{targetMemberRes1, targetMemberRes2} {
		_, err := cs.CreateUsageReservation(ctx, &store.UsageReservation{
			LimitDefinitionID: groupLimit.ID,
			SubjectID:         target.ID,
			ScopeType:         store.QuotaScopeGroup,
			ScopeID:           target.ID,
			ResourceID:        resID,
			Reserved:          1,
		})
		require.NoError(t, err)
	}

	// Target's child-group membership reservation in parent's scope (must be released).
	parentTargetRes := parent.ID + ":group:" + target.ID
	_, err = cs.CreateUsageReservation(ctx, &store.UsageReservation{
		LimitDefinitionID: groupLimit.ID,
		SubjectID:         parent.ID,
		ScopeType:         store.QuotaScopeGroup,
		ScopeID:           parent.ID,
		ResourceID:        parentTargetRes,
		Reserved:          1,
	})
	require.NoError(t, err)

	// Parent's other member reservations (must NOT be released).
	parentSiblingRes := parent.ID + ":group:" + sibling.ID
	parentUserRes := parent.ID + ":user:" + uuid.NewString()
	for _, resID := range []string{parentSiblingRes, parentUserRes} {
		_, err := cs.CreateUsageReservation(ctx, &store.UsageReservation{
			LimitDefinitionID: groupLimit.ID,
			SubjectID:         parent.ID,
			ScopeType:         store.QuotaScopeGroup,
			ScopeID:           parent.ID,
			ResourceID:        resID,
			Reserved:          1,
		})
		require.NoError(t, err)
	}

	// Unrelated group's reservation (must NOT be released).
	otherRes := other.ID + ":user:" + uuid.NewString()
	_, err = cs.CreateUsageReservation(ctx, &store.UsageReservation{
		LimitDefinitionID: groupLimit.ID,
		SubjectID:         other.ID,
		ScopeType:         store.QuotaScopeGroup,
		ScopeID:           other.ID,
		ResourceID:        otherRes,
		Reserved:          1,
	})
	require.NoError(t, err)

	// Live agent broker/project reservations and a system reservation, including
	// one whose scope_id happens to equal target.ID (must NEVER be released).
	liveAgentID := uuid.NewString()
	_, err = cs.CreateUsageReservation(ctx, &store.UsageReservation{
		LimitDefinitionID: brokerLimit.ID,
		SubjectID:         target.ID,
		ScopeType:         store.QuotaScopeBroker,
		ScopeID:           target.ID,
		ResourceID:        liveAgentID,
		Reserved:          1,
	})
	require.NoError(t, err)
	_, err = cs.CreateUsageReservation(ctx, &store.UsageReservation{
		LimitDefinitionID: projectLimit.ID,
		SubjectID:         target.ID,
		ScopeType:         store.QuotaScopeProject,
		ScopeID:           target.ID,
		ResourceID:        liveAgentID,
		Reserved:          1,
	})
	require.NoError(t, err)
	systemRes := uuid.NewString()
	_, err = cs.CreateUsageReservation(ctx, &store.UsageReservation{
		LimitDefinitionID: systemLimit.ID,
		SubjectID:         target.ID,
		ScopeType:         store.QuotaScopeSystem,
		ScopeID:           target.ID,
		ResourceID:        systemRes,
		Reserved:          1,
	})
	require.NoError(t, err)

	require.NoError(t, cs.DeleteGroup(ctx, target.ID))

	// Deleted group's own reservations are released.
	for _, resID := range []string{targetMemberRes1, targetMemberRes2} {
		active, err := cs.HasActiveReservation(ctx, groupLimit.ID, resID)
		require.NoError(t, err)
		assert.False(t, active, "expected reservation %s in deleted group scope to be released", resID)
	}
	n, err := cs.CountActiveReservations(ctx, groupLimit.ID, target.ID, store.QuotaScopeGroup, target.ID)
	require.NoError(t, err)
	assert.Zero(t, n)

	// Deleted group's membership reservation in parent is released.
	active, err := cs.HasActiveReservation(ctx, groupLimit.ID, parentTargetRes)
	require.NoError(t, err)
	assert.False(t, active, "expected parent's child-group reservation for deleted group to be released")

	// Parent's other reservations remain active.
	for _, resID := range []string{parentSiblingRes, parentUserRes} {
		active, err := cs.HasActiveReservation(ctx, groupLimit.ID, resID)
		require.NoError(t, err)
		assert.True(t, active, "parent's unrelated reservation %s must remain active", resID)
	}
	parentCount, err := cs.CountActiveReservations(ctx, groupLimit.ID, parent.ID, store.QuotaScopeGroup, parent.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), parentCount)

	// Unrelated group's reservation remains active.
	active, err = cs.HasActiveReservation(ctx, groupLimit.ID, otherRes)
	require.NoError(t, err)
	assert.True(t, active, "unrelated group's reservation must remain active")

	// Live agent's broker/project reservations and system reservation remain active.
	active, err = cs.HasActiveReservation(ctx, brokerLimit.ID, liveAgentID)
	require.NoError(t, err)
	assert.True(t, active, "live agent broker reservation must remain active")
	active, err = cs.HasActiveReservation(ctx, projectLimit.ID, liveAgentID)
	require.NoError(t, err)
	assert.True(t, active, "live agent project reservation must remain active")
	active, err = cs.HasActiveReservation(ctx, systemLimit.ID, systemRes)
	require.NoError(t, err)
	assert.True(t, active, "system reservation must remain active")
}

func TestDeleteGroup_ReservationReleaseAtomicRollback(t *testing.T) {
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	ctx := context.Background()

	ld := seedGroupMemberLimit(t, ctx, cs)

	parent := &store.Group{ID: uuid.NewString(), Name: "Parent RB", Slug: "parent-rb"}
	require.NoError(t, cs.CreateGroup(ctx, parent))
	child := &store.Group{ID: uuid.NewString(), Name: "Child RB", Slug: "child-rb", ParentID: parent.ID}
	require.NoError(t, cs.CreateGroup(ctx, child))

	childOwnRes := child.ID + ":user:" + uuid.NewString()
	_, err := cs.CreateUsageReservation(ctx, &store.UsageReservation{
		LimitDefinitionID: ld.ID,
		SubjectID:         child.ID,
		ScopeType:         store.QuotaScopeGroup,
		ScopeID:           child.ID,
		ResourceID:        childOwnRes,
		Reserved:          1,
	})
	require.NoError(t, err)

	parentChildRes := parent.ID + ":group:" + child.ID
	_, err = cs.CreateUsageReservation(ctx, &store.UsageReservation{
		LimitDefinitionID: ld.ID,
		SubjectID:         parent.ID,
		ScopeType:         store.QuotaScopeGroup,
		ScopeID:           parent.ID,
		ResourceID:        parentChildRes,
		Reserved:          1,
	})
	require.NoError(t, err)

	// 1. Failing the enclosing WithTx after tx.DeleteGroup rolls back both
	// the group deletion and the reservation releases.
	sentinel := errors.New("abort delete tx")
	err = cs.WithTx(ctx, func(tx store.Store) error {
		if err := tx.DeleteGroup(ctx, child.ID); err != nil {
			return err
		}
		return sentinel
	})
	require.ErrorIs(t, err, sentinel)

	got, err := cs.GetGroup(ctx, child.ID)
	require.NoError(t, err)
	assert.Equal(t, child.ID, got.ID)

	active, err := cs.HasActiveReservation(ctx, ld.ID, childOwnRes)
	require.NoError(t, err)
	assert.True(t, active, "child's own reservation must remain active after rolled-back delete")

	active, err = cs.HasActiveReservation(ctx, ld.ID, parentChildRes)
	require.NoError(t, err)
	assert.True(t, active, "parent's child-group reservation must remain active after rolled-back delete")

	// 2. Deleting a non-existent group returns ErrNotFound and does not
	// release reservations.
	ghostID := uuid.NewString()
	ghostRes := ghostID + ":user:" + uuid.NewString()
	_, err = cs.CreateUsageReservation(ctx, &store.UsageReservation{
		LimitDefinitionID: ld.ID,
		SubjectID:         ghostID,
		ScopeType:         store.QuotaScopeGroup,
		ScopeID:           ghostID,
		ResourceID:        ghostRes,
		Reserved:          1,
	})
	require.NoError(t, err)

	err = cs.DeleteGroup(ctx, ghostID)
	require.ErrorIs(t, err, store.ErrNotFound)

	active, err = cs.HasActiveReservation(ctx, ld.ID, ghostRes)
	require.NoError(t, err)
	assert.True(t, active, "failed DeleteGroup (ErrNotFound) must not release reservations")
}

// TestDeleteGroup_RowLockOnPostgresBeforeParentQuery verifies that on Postgres
// DeleteGroup locks the target groups row FOR UPDATE as its first statement
// inside the transaction (before querying group_child_groups for parents),
// while on SQLite it omits FOR UPDATE and runs the parent query directly.
func TestDeleteGroup_RowLockOnPostgresBeforeParentQuery(t *testing.T) {
	const id = "00000000-0000-0000-0000-00000000abcd"
	for _, tc := range []struct {
		dialect string
		wantPG  bool
	}{
		{dialect.Postgres, true},
		{dialect.SQLite, false},
	} {
		t.Run(tc.dialect, func(t *testing.T) {
			drv := &captureDriver{dialectName: tc.dialect}
			gs := NewGroupStore(ent.NewClient(ent.Driver(drv)))
			err := gs.DeleteGroup(context.Background(), id)
			require.ErrorIs(t, err, errCaptured, "captureDriver fails the first statement")

			drv.mu.Lock()
			stmts := append([]string(nil), drv.stmts...)
			drv.mu.Unlock()
			require.Len(t, stmts, 1, "expected exactly the first statement before capture error, got %v", stmts)

			first := stmts[0]
			if tc.wantPG {
				assert.Contains(t, first, "FOR UPDATE", "Postgres DeleteGroup must lock target group row FOR UPDATE first")
				assert.Contains(t, first, `"groups"`, "FOR UPDATE query must target the groups table")
				assert.NotContains(t, first, "group_child_groups", "row lock must execute before querying parent groups")
			} else {
				assert.NotContains(t, first, "FOR UPDATE", "SQLite DeleteGroup must not emit FOR UPDATE")
				assert.Contains(t, first, "group_child_groups", "SQLite DeleteGroup should proceed directly to parent query")
			}
		})
	}
}

// TestDeleteGroup_LocksGroupRowBeforeReadingParents_Postgres pins the Postgres
// READ COMMITTED serialization between a concurrent AddGroupMember (parent ->
// child) and DeleteGroup(child): holding the M2M FK FOR KEY SHARE lock on the
// child group row blocks DeleteGroup at its FOR UPDATE lock before parentIDs is
// queried, so once the add commits, DeleteGroup sees the parent and releases
// the "<parent>:group:<child>" reservation.
func TestDeleteGroup_LocksGroupRowBeforeReadingParents_Postgres(t *testing.T) {
	if !enttest.Active() {
		t.Skip("Postgres enttest harness not active (set SCION_TEST_POSTGRES_URL with -tags integration)")
	}
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	ctx := context.Background()

	ld := seedGroupMemberLimit(t, ctx, cs)

	parent := &store.Group{ID: uuid.NewString(), Name: "Parent PG Lock", Slug: "parent-pg-lock"}
	require.NoError(t, cs.CreateGroup(ctx, parent))
	child := &store.Group{ID: uuid.NewString(), Name: "Child PG Lock", Slug: "child-pg-lock"}
	require.NoError(t, cs.CreateGroup(ctx, child))

	parentUID := uuid.MustParse(parent.ID)
	childUID := uuid.MustParse(child.ID)
	parentChildRes := parent.ID + ":group:" + child.ID

	tx, err := client.Tx(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()

	// Adding child as a child group inserts into group_child_groups and takes
	// FOR KEY SHARE on groups(id = childUID) in Postgres.
	require.NoError(t, tx.Group.UpdateOneID(parentUID).AddChildGroupIDs(childUID).Exec(ctx))
	_, err = NewCompositeStore(tx.Client()).CreateUsageReservation(ctx, &store.UsageReservation{
		LimitDefinitionID: ld.ID,
		SubjectID:         parent.ID,
		ScopeType:         store.QuotaScopeGroup,
		ScopeID:           parent.ID,
		ResourceID:        parentChildRes,
		Reserved:          1,
	})
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { done <- cs.DeleteGroup(ctx, child.ID) }()

	select {
	case err := <-done:
		t.Fatalf("DeleteGroup did not block on target group row lock: %v", err)
	case <-time.After(300 * time.Millisecond):
	}

	require.NoError(t, tx.Commit())

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(15 * time.Second):
		t.Fatal("DeleteGroup hung waiting for target group row lock")
	}

	active, err := cs.HasActiveReservation(ctx, ld.ID, parentChildRes)
	require.NoError(t, err)
	assert.False(t, active, "parent's child-group reservation committed before DeleteGroup unblocked must be released")
}

// TestDeleteGroup_NonCanonicalUUIDReleasesReservations verifies that passing a
// non-canonical UUID string (e.g. uppercase hex) to DeleteGroup still releases
// both the deleted group's own reservations and its parent-group membership
// reservation stored under the canonical lowercase UUID.
func TestDeleteGroup_NonCanonicalUUIDReleasesReservations(t *testing.T) {
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	ctx := context.Background()

	ld := seedGroupMemberLimit(t, ctx, cs)

	parent := &store.Group{ID: uuid.NewString(), Name: "Parent NonCanon", Slug: "parent-noncanon"}
	require.NoError(t, cs.CreateGroup(ctx, parent))
	child := &store.Group{ID: "a" + uuid.NewString()[1:], Name: "Child NonCanon", Slug: "child-noncanon", ParentID: parent.ID}
	require.NoError(t, cs.CreateGroup(ctx, child))

	childOwnRes := child.ID + ":user:" + uuid.NewString()
	_, err := cs.CreateUsageReservation(ctx, &store.UsageReservation{
		LimitDefinitionID: ld.ID,
		SubjectID:         child.ID,
		ScopeType:         store.QuotaScopeGroup,
		ScopeID:           child.ID,
		ResourceID:        childOwnRes,
		Reserved:          1,
	})
	require.NoError(t, err)

	parentChildRes := parent.ID + ":group:" + child.ID
	_, err = cs.CreateUsageReservation(ctx, &store.UsageReservation{
		LimitDefinitionID: ld.ID,
		SubjectID:         parent.ID,
		ScopeType:         store.QuotaScopeGroup,
		ScopeID:           parent.ID,
		ResourceID:        parentChildRes,
		Reserved:          1,
	})
	require.NoError(t, err)

	nonCanonicalID := strings.ToUpper(child.ID)
	require.NotEqual(t, child.ID, nonCanonicalID, "test UUID must have hex letters to differ when uppercased")

	require.NoError(t, cs.DeleteGroup(ctx, nonCanonicalID))

	active, err := cs.HasActiveReservation(ctx, ld.ID, childOwnRes)
	require.NoError(t, err)
	assert.False(t, active, "deleted group's own reservation must be released when DeleteGroup receives non-canonical UUID")

	active, err = cs.HasActiveReservation(ctx, ld.ID, parentChildRes)
	require.NoError(t, err)
	assert.False(t, active, "parent's child-group reservation must be released when DeleteGroup receives non-canonical UUID")
}
