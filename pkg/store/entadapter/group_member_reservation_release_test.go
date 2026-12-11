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
	"fmt"
	"strings"
	"testing"
	"time"

	entgo "entgo.io/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// reserveForTest creates an active usage reservation and returns its ID.
func reserveForTest(t *testing.T, ctx context.Context, cs *CompositeStore, limitID, scopeType, scopeID, resourceID string) string {
	t.Helper()
	subjectID := scopeID
	if subjectID == "" {
		subjectID = scopeType
	}
	r, err := cs.CreateUsageReservation(ctx, &store.UsageReservation{
		LimitDefinitionID: limitID,
		SubjectID:         subjectID,
		ScopeType:         scopeType,
		ScopeID:           scopeID,
		ResourceID:        resourceID,
		Reserved:          1,
	})
	require.NoError(t, err)
	return r.ID
}

// reserveGroupMemberSlotForTest creates the max_members_per_group
// reservation the hub creates when memberID joins groupID
// (groupMembershipQuotaID in pkg/hub: "<groupID>:<memberType>:<memberID>",
// scope group/<groupID>) and returns the reservation ID. memberID is used as
// given, as the hub does with the ID from the request.
func reserveGroupMemberSlotForTest(t *testing.T, ctx context.Context, cs *CompositeStore, limitID, groupID, memberType, memberID string) string {
	t.Helper()
	return reserveForTest(t, ctx, cs, limitID, store.QuotaScopeGroup, groupID, groupID+":"+memberType+":"+memberID)
}

// reservationReleasedAt returns the reservation's released_at (nil while
// it is active).
func reservationReleasedAt(t *testing.T, cs *CompositeStore, id string) *time.Time {
	t.Helper()
	r, err := cs.client.UsageReservation.Get(context.Background(), uuid.MustParse(id))
	require.NoError(t, err)
	return r.ReleasedAt
}

func assertReleased(t *testing.T, cs *CompositeStore, ids ...string) {
	t.Helper()
	for _, id := range ids {
		assert.NotNil(t, reservationReleasedAt(t, cs, id), "reservation %s must be released", id)
	}
}

func assertActive(t *testing.T, cs *CompositeStore, ids ...string) {
	t.Helper()
	for _, id := range ids {
		assert.Nil(t, reservationReleasedAt(t, cs, id), "reservation %s must stay active", id)
	}
}

// addExpiredMembership inserts a membership of memberID in groupID whose
// expires_at has already passed: the row still exists (it still holds its
// reservation) but no longer confers anything. expires_at is immutable, so
// the row is written directly.
func addExpiredMembership(t *testing.T, cs *CompositeStore, groupID, memberType, memberID string) {
	t.Helper()
	ctx := context.Background()
	create := cs.client.GroupMembership.Create().
		SetGroupID(uuid.MustParse(groupID)).
		SetExpiresAt(time.Now().Add(-time.Hour))
	if memberType == store.GroupMemberTypeUser {
		create.SetUserID(uuid.MustParse(memberID))
	} else {
		create.SetAgentID(uuid.MustParse(memberID))
	}
	_, err := create.Save(ctx)
	require.NoError(t, err)
	_, err = cs.GetGroupMembership(ctx, groupID, memberType, memberID)
	require.ErrorIs(t, err, store.ErrNotFound, "the expired membership no longer confers anything")
}

// failReservationUpdates makes every usage-reservation update on cs's client
// (and on any transaction opened from it, which shares the client's hooks)
// fail with the returned error.
func failReservationUpdates(cs *CompositeStore) error {
	boom := errors.New("reservation update failed")
	cs.client.UsageReservation.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			if m.Op().Is(entgo.OpUpdate | entgo.OpUpdateOne) {
				return nil, boom
			}
			return next.Mutate(ctx, m)
		})
	})
	return boom
}

// seedOtherLimit creates a second limit definition, so a reservation with
// the same resource_id as a group member slot can exist in another scope
// (resource_id is unique per limit among active reservations).
func seedOtherLimit(t *testing.T, ctx context.Context, cs *CompositeStore) *store.LimitDefinition {
	t.Helper()
	ld, err := cs.CreateLimitDefinition(ctx, &store.LimitDefinition{
		Name:         "test_other_limit",
		ResourceType: "project",
		Unit:         "count",
		DefaultValue: 5,
	})
	require.NoError(t, err)
	return ld
}

// Deleting a user removes its memberships (DeleteGroupMembershipsForUser,
// then DeleteUser, as deleteUserRowCascadeModeTx does). The user's
// max_members_per_group reservations in every group are released with them,
// including the one held by an expired membership. Other members'
// reservations, reservations in other scope types, and already released
// reservations stay as they were.
func TestDeleteGroupMembershipsForUser_ReleasesMemberReservations(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	ld := seedGroupMemberLimit(t, ctx, cs)
	other := seedOtherLimit(t, ctx, cs)

	gone := newCleanupUser(t, cs, "gone@example.com")
	stays := newCleanupUser(t, cs, "stays@example.com")
	g1 := newCleanupGroup(t, cs, "res-g1")
	g2 := newCleanupGroup(t, cs, "res-g2")
	g3 := newCleanupGroup(t, cs, "res-g3")
	addCleanupMember(t, cs, g1, store.GroupMemberTypeUser, gone, store.GroupMemberRoleMember)
	addCleanupMember(t, cs, g2, store.GroupMemberTypeUser, gone, store.GroupMemberRoleMember)
	addExpiredMembership(t, cs, g3, store.GroupMemberTypeUser, gone)
	addCleanupMember(t, cs, g1, store.GroupMemberTypeUser, stays, store.GroupMemberRoleMember)

	goneG1 := reserveGroupMemberSlotForTest(t, ctx, cs, ld.ID, g1, store.GroupMemberTypeUser, gone)
	goneG2 := reserveGroupMemberSlotForTest(t, ctx, cs, ld.ID, g2, store.GroupMemberTypeUser, gone)
	goneG3Expired := reserveGroupMemberSlotForTest(t, ctx, cs, ld.ID, g3, store.GroupMemberTypeUser, gone)
	staysG1 := reserveGroupMemberSlotForTest(t, ctx, cs, ld.ID, g1, store.GroupMemberTypeUser, stays)
	// Same resource_id and scope_id as goneG1, but not a group scope.
	projectScoped := reserveForTest(t, ctx, cs, other.ID, store.QuotaScopeProject, g1, g1+":user:"+gone)
	// An earlier, already released slot of the same member keeps its
	// released_at.
	oldID := reserveGroupMemberSlotForTest(t, ctx, cs, other.ID, g2, store.GroupMemberTypeUser, gone)
	require.NoError(t, cs.ReleaseReservationByID(ctx, oldID))
	oldReleasedAt := reservationReleasedAt(t, cs, oldID)
	require.NotNil(t, oldReleasedAt)

	require.NoError(t, cs.WithTx(ctx, func(tx store.Store) error {
		n, err := tx.DeleteGroupMembershipsForUser(ctx, gone)
		if err != nil {
			return err
		}
		assert.Equal(t, 3, n, "every membership is deleted, the expired one included")
		return tx.DeleteUser(ctx, gone)
	}))

	assertReleased(t, cs, goneG1, goneG2, goneG3Expired)
	assertActive(t, cs, staysG1, projectScoped)
	assert.Equal(t, *oldReleasedAt, *reservationReleasedAt(t, cs, oldID), "a released reservation is not touched again")
	n, err := cs.CountActiveReservations(ctx, ld.ID, g1, store.QuotaScopeGroup, g1)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n, "only the other member still counts toward g1")
}

// The ID passed in may be spelled in upper case (the store accepts any UUID
// spelling), and the hub builds a reservation key from the member ID as the
// add-member request spelled it, so a key can carry an upper-case member ID
// while the membership row holds the canonical one. Both are released.
func TestDeleteGroupMembershipsForUser_UppercaseUUIDs(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	ld := seedGroupMemberLimit(t, ctx, cs)

	gone := newCleanupUser(t, cs, "gone@example.com")
	stays := newCleanupUser(t, cs, "stays@example.com")
	g1 := newCleanupGroup(t, cs, "upper-g1")
	g2 := newCleanupGroup(t, cs, "upper-g2")
	addCleanupMember(t, cs, g1, store.GroupMemberTypeUser, gone, store.GroupMemberRoleMember)
	// Added with an upper-case member ID, as an API client may send it.
	addCleanupMember(t, cs, g2, store.GroupMemberTypeUser, strings.ToUpper(gone), store.GroupMemberRoleMember)
	addCleanupMember(t, cs, g2, store.GroupMemberTypeUser, strings.ToUpper(stays), store.GroupMemberRoleMember)

	canonicalKey := reserveGroupMemberSlotForTest(t, ctx, cs, ld.ID, g1, store.GroupMemberTypeUser, gone)
	upperKey := reserveGroupMemberSlotForTest(t, ctx, cs, ld.ID, g2, store.GroupMemberTypeUser, strings.ToUpper(gone))
	otherUpperKey := reserveGroupMemberSlotForTest(t, ctx, cs, ld.ID, g2, store.GroupMemberTypeUser, strings.ToUpper(stays))

	n, err := cs.DeleteGroupMembershipsForUser(ctx, strings.ToUpper(gone))
	require.NoError(t, err)
	assert.Equal(t, 2, n)

	assertReleased(t, cs, canonicalKey, upperKey)
	assertActive(t, cs, otherUpperKey)
}

// When releasing the reservations fails, the membership delete is rolled
// back with it: the function runs in its own transaction when called outside
// WithTx (runInEntTx), and inside WithTx the caller's transaction is rolled
// back on the returned error.
func TestDeleteGroupMembershipsForUser_ReleaseFailureRollsBack(t *testing.T) {
	ctx := context.Background()
	for _, inTx := range []bool{false, true} {
		t.Run(fmt.Sprintf("inTx=%v", inTx), func(t *testing.T) {
			cs := newTestCompositeStore(t)
			ld := seedGroupMemberLimit(t, ctx, cs)
			gone := newCleanupUser(t, cs, "gone@example.com")
			g1 := newCleanupGroup(t, cs, "rb-g1")
			g2 := newCleanupGroup(t, cs, "rb-g2")
			addCleanupMember(t, cs, g1, store.GroupMemberTypeUser, gone, store.GroupMemberRoleMember)
			addCleanupMember(t, cs, g2, store.GroupMemberTypeUser, gone, store.GroupMemberRoleMember)
			r1 := reserveGroupMemberSlotForTest(t, ctx, cs, ld.ID, g1, store.GroupMemberTypeUser, gone)
			r2 := reserveGroupMemberSlotForTest(t, ctx, cs, ld.ID, g2, store.GroupMemberTypeUser, gone)
			boom := failReservationUpdates(cs)

			var err error
			if inTx {
				err = cs.WithTx(ctx, func(tx store.Store) error {
					_, err := tx.DeleteGroupMembershipsForUser(ctx, gone)
					return err
				})
			} else {
				_, err = cs.DeleteGroupMembershipsForUser(ctx, gone)
			}
			require.ErrorIs(t, err, boom)

			for _, g := range []string{g1, g2} {
				_, err := cs.GetGroupMembership(ctx, g, store.GroupMemberTypeUser, gone)
				assert.NoError(t, err, "the user keeps its membership in %s", g)
			}
			assertActive(t, cs, r1, r2)
		})
	}
}

// Deleting an agent (CompositeStore.DeleteAgent, which calls
// DeleteGroupMembershipsForAgents) releases the agent's
// max_members_per_group reservations and nothing else.
func TestDeleteAgent_ReleasesGroupMemberReservations(t *testing.T) {
	ctx := context.Background()
	f := newAgentGroupFixture(t)
	ld := seedGroupMemberLimit(t, ctx, f.cs)
	other := seedOtherLimit(t, ctx, f.cs)
	aRes := reserveGroupMemberSlotForTest(t, ctx, f.cs, ld.ID, f.group, store.GroupMemberTypeAgent, f.a.ID)
	bRes := reserveGroupMemberSlotForTest(t, ctx, f.cs, ld.ID, f.group, store.GroupMemberTypeAgent, f.b.ID)
	ownerRes := reserveGroupMemberSlotForTest(t, ctx, f.cs, ld.ID, f.group, store.GroupMemberTypeUser, f.owner)
	// An unrelated group's member reservation must not be touched.
	otherGroupRes := reserveGroupMemberSlotForTest(t, ctx, f.cs, ld.ID, uuid.NewString(), store.GroupMemberTypeUser, uuid.NewString())
	// Same key, not a group scope.
	systemRes := reserveForTest(t, ctx, f.cs, other.ID, store.QuotaScopeSystem, "", f.group+":agent:"+f.a.ID)

	require.NoError(t, f.cs.DeleteAgent(ctx, f.a.ID))

	assertReleased(t, f.cs, aRes)
	assertActive(t, f.cs, bRes, ownerRes, otherGroupRes, systemRes)
}

// Deleting a project deletes its agents' memberships across several groups
// (DeleteGroupMembershipsForAgents with several IDs), including an expired
// one and one added with an upper-case agent ID, and releases all of their
// reservations; other members keep theirs.
func TestDeleteProject_ReleasesGroupMemberReservationsAcrossGroups(t *testing.T) {
	ctx := context.Background()
	f := newAgentGroupFixture(t)
	ld := seedGroupMemberLimit(t, ctx, f.cs)
	g2 := newCleanupGroup(t, f.cs, "gm-group-2")
	addExpiredMembership(t, f.cs, g2, store.GroupMemberTypeAgent, f.a.ID)
	addCleanupMember(t, f.cs, g2, store.GroupMemberTypeAgent, strings.ToUpper(f.b.ID), store.GroupMemberRoleMember)
	addCleanupMember(t, f.cs, g2, store.GroupMemberTypeUser, f.owner, store.GroupMemberRoleOwner)

	released := []string{
		reserveGroupMemberSlotForTest(t, ctx, f.cs, ld.ID, f.group, store.GroupMemberTypeAgent, f.a.ID),
		reserveGroupMemberSlotForTest(t, ctx, f.cs, ld.ID, f.group, store.GroupMemberTypeAgent, f.b.ID),
		reserveGroupMemberSlotForTest(t, ctx, f.cs, ld.ID, g2, store.GroupMemberTypeAgent, f.a.ID),
		reserveGroupMemberSlotForTest(t, ctx, f.cs, ld.ID, g2, store.GroupMemberTypeAgent, strings.ToUpper(f.b.ID)),
	}
	kept := []string{
		reserveGroupMemberSlotForTest(t, ctx, f.cs, ld.ID, f.group, store.GroupMemberTypeUser, f.owner),
		reserveGroupMemberSlotForTest(t, ctx, f.cs, ld.ID, g2, store.GroupMemberTypeUser, f.owner),
	}

	require.NoError(t, f.cs.DeleteProject(ctx, f.projectID))

	assertReleased(t, f.cs, released...)
	assertActive(t, f.cs, kept...)
	for _, g := range []string{f.group, g2} {
		n, err := f.cs.CountActiveReservations(ctx, ld.ID, g, store.QuotaScopeGroup, g)
		require.NoError(t, err)
		assert.Equal(t, int64(1), n, "only the user owner still counts toward %s", g)
	}
}

// DeleteGroupMembershipsForAgents called with upper-case IDs, and with more
// agents than one delete batch (groupMembershipDeleteBatchSize), releases
// every agent's reservation in every batch.
func TestDeleteGroupMembershipsForAgents_UppercaseIDsAndBatches(t *testing.T) {
	ctx := context.Background()
	f := newAgentGroupFixture(t)
	ld := seedGroupMemberLimit(t, ctx, f.cs)
	g2 := newCleanupGroup(t, f.cs, "gm-batch")

	ids := []string{f.a.ID, f.b.ID}
	for i := 0; len(ids) <= groupMembershipDeleteBatchSize; i++ {
		a := makeAgent(f.projectID, fmt.Sprintf("gm-batch-%d", i))
		require.NoError(t, f.cs.CreateAgent(ctx, a))
		ids = append(ids, a.ID)
	}
	var released []string
	upper := make([]string, 0, len(ids))
	for _, id := range ids {
		addCleanupMember(t, f.cs, g2, store.GroupMemberTypeAgent, id, store.GroupMemberRoleMember)
		released = append(released, reserveGroupMemberSlotForTest(t, ctx, f.cs, ld.ID, g2, store.GroupMemberTypeAgent, id))
		upper = append(upper, strings.ToUpper(id))
	}
	released = append(released, reserveGroupMemberSlotForTest(t, ctx, f.cs, ld.ID, f.group, store.GroupMemberTypeAgent, f.a.ID))
	ownerRes := reserveGroupMemberSlotForTest(t, ctx, f.cs, ld.ID, f.group, store.GroupMemberTypeUser, f.owner)

	n, err := f.cs.DeleteGroupMembershipsForAgents(ctx, upper)
	require.NoError(t, err)
	assert.Equal(t, len(ids)+2, n, "every agent's membership in the batch group, plus a and b in the fixture group")

	assertReleased(t, f.cs, released...)
	assertActive(t, f.cs, ownerRes)
}

// When releasing the reservations fails, the agents' membership delete is
// rolled back with it, whether DeleteGroupMembershipsForAgents runs on its
// own (its own transaction) or inside DeleteAgent's transaction.
func TestDeleteGroupMembershipsForAgents_ReleaseFailureRollsBack(t *testing.T) {
	ctx := context.Background()
	for _, viaDeleteAgent := range []bool{false, true} {
		t.Run(fmt.Sprintf("viaDeleteAgent=%v", viaDeleteAgent), func(t *testing.T) {
			f := newAgentGroupFixture(t)
			ld := seedGroupMemberLimit(t, ctx, f.cs)
			aRes := reserveGroupMemberSlotForTest(t, ctx, f.cs, ld.ID, f.group, store.GroupMemberTypeAgent, f.a.ID)
			boom := failReservationUpdates(f.cs)

			var err error
			if viaDeleteAgent {
				err = f.cs.DeleteAgent(ctx, f.a.ID)
			} else {
				_, err = f.cs.DeleteGroupMembershipsForAgents(ctx, []string{f.a.ID, f.b.ID})
			}
			require.ErrorIs(t, err, boom)

			_, err = f.cs.GetAgent(ctx, f.a.ID)
			require.NoError(t, err, "agent survives")
			assert.Equal(t, 3, membershipRowCount(t, f.cs, f.group), "no membership was removed")
			assertActive(t, f.cs, aRes)
		})
	}
}

// When the agent row delete fails after the release, DeleteAgent's
// transaction rolls back the release too: the agent keeps its membership and
// its reservation.
func TestDeleteAgent_FailedDeleteKeepsGroupMemberReservation(t *testing.T) {
	ctx := context.Background()
	f := newAgentGroupFixture(t)
	ld := seedGroupMemberLimit(t, ctx, f.cs)
	aRes := reserveGroupMemberSlotForTest(t, ctx, f.cs, ld.ID, f.group, store.GroupMemberTypeAgent, f.a.ID)
	boom := failAgentDeletes(f.cs)

	require.ErrorIs(t, f.cs.DeleteAgent(ctx, f.a.ID), boom)

	_, err := f.cs.GetGroupMembership(ctx, f.group, store.GroupMemberTypeAgent, f.a.ID)
	assert.NoError(t, err, "the agent keeps its membership")
	assertActive(t, f.cs, aRes)
}
