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

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAddGroupMember_DuplicateInTxDoesNotPoisonTransaction verifies that
// re-adding an existing member via AddGroupMember inside WithTx returns
// store.ErrAlreadyExists without aborting the enclosing transaction (on
// PostgreSQL, a raw unique-constraint violation raises SQLSTATE 25P02 and
// rolls back subsequent statements in the same transaction; ptone/scion#11439).
func TestAddGroupMember_DuplicateInTxDoesNotPoisonTransaction(t *testing.T) {
	ctx := context.Background()

	t.Run("user", func(t *testing.T) {
		cs := newTestCompositeStore(t)

		userID := uuid.NewString()
		require.NoError(t, cs.CreateUser(ctx, &store.User{
			ID:          userID,
			Email:       "dup-user-tx@example.com",
			DisplayName: "Dup User",
			Role:        store.UserRoleMember,
			Status:      store.UserStatusActive,
			Created:     time.Now().UTC(),
		}))

		groupID := uuid.NewString()
		require.NoError(t, cs.CreateGroup(ctx, &store.Group{
			ID:        groupID,
			Name:      "Hub Members",
			Slug:      "hub-members-dup-tx",
			GroupType: store.GroupTypeExplicit,
		}))

		rd, err := cs.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID:          uuid.NewString(),
			Name:        "hub-viewer-dup-tx",
			ScopeType:   store.RoleScopeSystem,
			System:      true,
			Permissions: []string{"project.read"},
		})
		require.NoError(t, err)

		rb, err := cs.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: rd.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      userID,
			ScopeType:        store.RoleScopeSystem,
			CreatedBy:        store.SystemBackfillCreatedBy,
		})
		require.NoError(t, err)

		first := &store.GroupMember{
			GroupID:    groupID,
			MemberType: store.GroupMemberTypeUser,
			MemberID:   userID,
			Role:       store.GroupMemberRoleMember,
			AddedBy:    "seed",
		}
		require.NoError(t, cs.AddGroupMember(ctx, first))
		require.False(t, first.AddedAt.IsZero(), "first add should populate AddedAt")

		// Inside a transaction: re-adding the existing member must return
		// ErrAlreadyExists without poisoning the transaction, so the following
		// DeleteRoleBinding succeeds and commits.
		err = cs.WithTx(ctx, func(tx store.Store) error {
			addErr := tx.AddGroupMember(ctx, &store.GroupMember{
				GroupID:    groupID,
				MemberType: store.GroupMemberTypeUser,
				MemberID:   userID,
				Role:       store.GroupMemberRoleAdmin,
				AddedBy:    "re-add",
			})
			assert.ErrorIs(t, addErr, store.ErrAlreadyExists)
			return tx.DeleteRoleBinding(ctx, rb.ID)
		})
		require.NoError(t, err, "transaction must not be poisoned by duplicate AddGroupMember")

		// Role binding deletion must have committed.
		bindings, err := cs.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, userID)
		require.NoError(t, err)
		assert.Empty(t, bindings, "subsequent DeleteRoleBinding in the same tx must persist")

		// Original membership row must remain intact and unmodified.
		got, err := cs.GetGroupMembership(ctx, groupID, store.GroupMemberTypeUser, userID)
		require.NoError(t, err)
		assert.Equal(t, store.GroupMemberRoleMember, got.Role)
		assert.Equal(t, "seed", got.AddedBy)
		assert.True(t, first.AddedAt.Equal(got.AddedAt), "AddedAt should round-trip identically (%v vs %v)", first.AddedAt, got.AddedAt)
	})

	t.Run("agent", func(t *testing.T) {
		cs := newTestCompositeStore(t)

		projectID := uuid.NewString()
		require.NoError(t, cs.CreateProject(ctx, &store.Project{
			ID:      projectID,
			Name:    "Dup Agent Project",
			Slug:    "dup-agent-project",
			Created: time.Now().UTC(),
			Updated: time.Now().UTC(),
		}))

		agentID := uuid.NewString()
		require.NoError(t, cs.CreateAgent(ctx, &store.Agent{
			ID:        agentID,
			Slug:      "dup-agent",
			Name:      "Dup Agent",
			ProjectID: projectID,
			Phase:     "stopped",
			Created:   time.Now().UTC(),
			Updated:   time.Now().UTC(),
		}))

		groupID := uuid.NewString()
		require.NoError(t, cs.CreateGroup(ctx, &store.Group{
			ID:        groupID,
			Name:      "Agent Group",
			Slug:      "agent-group-dup-tx",
			GroupType: store.GroupTypeExplicit,
		}))

		rd, err := cs.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID:          uuid.NewString(),
			Name:        "agent-viewer-dup-tx",
			ScopeType:   store.RoleScopeSystem,
			System:      true,
			Permissions: []string{"project.read"},
		})
		require.NoError(t, err)

		rb, err := cs.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: rd.ID,
			PrincipalType:    store.RoleBindingPrincipalAgent,
			PrincipalID:      agentID,
			ScopeType:        store.RoleScopeSystem,
			CreatedBy:        store.SystemBackfillCreatedBy,
		})
		require.NoError(t, err)

		first := &store.GroupMember{
			GroupID:    groupID,
			MemberType: store.GroupMemberTypeAgent,
			MemberID:   agentID,
			Role:       store.GroupMemberRoleMember,
			AddedBy:    "seed",
		}
		require.NoError(t, cs.AddGroupMember(ctx, first))
		require.False(t, first.AddedAt.IsZero())

		err = cs.WithTx(ctx, func(tx store.Store) error {
			addErr := tx.AddGroupMember(ctx, &store.GroupMember{
				GroupID:    groupID,
				MemberType: store.GroupMemberTypeAgent,
				MemberID:   agentID,
				Role:       store.GroupMemberRoleAdmin,
				AddedBy:    "re-add",
			})
			assert.ErrorIs(t, addErr, store.ErrAlreadyExists)
			return tx.DeleteRoleBinding(ctx, rb.ID)
		})
		require.NoError(t, err, "transaction must not be poisoned by duplicate agent AddGroupMember")

		bindings, err := cs.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalAgent, agentID)
		require.NoError(t, err)
		assert.Empty(t, bindings)

		got, err := cs.GetGroupMembership(ctx, groupID, store.GroupMemberTypeAgent, agentID)
		require.NoError(t, err)
		assert.Equal(t, store.GroupMemberRoleMember, got.Role)
		assert.Equal(t, "seed", got.AddedBy)
	})

	t.Run("group", func(t *testing.T) {
		cs := newTestCompositeStore(t)

		parentID := uuid.NewString()
		require.NoError(t, cs.CreateGroup(ctx, &store.Group{
			ID:        parentID,
			Name:      "Parent Group",
			Slug:      "parent-group-dup-tx",
			GroupType: store.GroupTypeExplicit,
		}))

		childID := uuid.NewString()
		require.NoError(t, cs.CreateGroup(ctx, &store.Group{
			ID:        childID,
			Name:      "Child Group",
			Slug:      "child-group-dup-tx",
			GroupType: store.GroupTypeExplicit,
		}))

		rd, err := cs.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID:          uuid.NewString(),
			Name:        "group-viewer-dup-tx",
			ScopeType:   store.RoleScopeSystem,
			System:      true,
			Permissions: []string{"project.read"},
		})
		require.NoError(t, err)

		rb, err := cs.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: rd.ID,
			PrincipalType:    store.RoleBindingPrincipalGroup,
			PrincipalID:      childID,
			ScopeType:        store.RoleScopeSystem,
			CreatedBy:        store.SystemBackfillCreatedBy,
		})
		require.NoError(t, err)

		require.NoError(t, cs.AddGroupMember(ctx, &store.GroupMember{
			GroupID:    parentID,
			MemberType: store.GroupMemberTypeGroup,
			MemberID:   childID,
			Role:       store.GroupMemberRoleMember,
		}))

		err = cs.WithTx(ctx, func(tx store.Store) error {
			addErr := tx.AddGroupMember(ctx, &store.GroupMember{
				GroupID:    parentID,
				MemberType: store.GroupMemberTypeGroup,
				MemberID:   childID,
				Role:       store.GroupMemberRoleMember,
			})
			// Ent's M2M AddChildGroupIDs uses ON CONFLICT DO NOTHING and returns
			// nil on duplicate edges, leaving the transaction healthy.
			assert.NoError(t, addErr)
			return tx.DeleteRoleBinding(ctx, rb.ID)
		})
		require.NoError(t, err, "transaction must not be poisoned by duplicate child-group AddGroupMember")

		bindings, err := cs.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalGroup, childID)
		require.NoError(t, err)
		assert.Empty(t, bindings)
	})
}

// TestAddGroupMember_NonDuplicateErrorsUnchanged verifies that conflict-safe
// duplicate handling still surfaces non-duplicate errors (missing user FK,
// expired replacement) identically to before.
func TestAddGroupMember_NonDuplicateErrorsUnchanged(t *testing.T) {
	cs := newTestCompositeStore(t)
	ctx := context.Background()

	groupID := uuid.NewString()
	require.NoError(t, cs.CreateGroup(ctx, &store.Group{
		ID:        groupID,
		Name:      "Error Group",
		Slug:      "error-group-dup-tx",
		GroupType: store.GroupTypeExplicit,
	}))

	// Non-existent user must fail with ErrInvalidInput (FK violation), not ErrAlreadyExists.
	err := cs.AddGroupMember(ctx, &store.GroupMember{
		GroupID:    groupID,
		MemberType: store.GroupMemberTypeUser,
		MemberID:   uuid.NewString(),
		Role:       store.GroupMemberRoleMember,
	})
	require.ErrorIs(t, err, store.ErrInvalidInput)

	// An expired membership is replaced rather than rejected as ErrAlreadyExists.
	userID := uuid.NewString()
	require.NoError(t, cs.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       "expired-replace@example.com",
		DisplayName: "Expired User",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Created:     time.Now().UTC(),
	}))
	past := time.Now().UTC().Add(-time.Hour)
	require.NoError(t, cs.AddGroupMember(ctx, &store.GroupMember{
		GroupID:    groupID,
		MemberType: store.GroupMemberTypeUser,
		MemberID:   userID,
		Role:       store.GroupMemberRoleMember,
		ExpiresAt:  &past,
	}))
	require.NoError(t, cs.AddGroupMember(ctx, &store.GroupMember{
		GroupID:    groupID,
		MemberType: store.GroupMemberTypeUser,
		MemberID:   userID,
		Role:       store.GroupMemberRoleAdmin,
	}))
	got, err := cs.GetGroupMembership(ctx, groupID, store.GroupMemberTypeUser, userID)
	require.NoError(t, err)
	assert.Equal(t, store.GroupMemberRoleAdmin, got.Role)
	assert.Nil(t, got.ExpiresAt)
}
