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

// TestCreateRoleBinding_DuplicateInTxDoesNotPoisonTransaction verifies that
// re-creating an existing role binding via CreateRoleBinding (or
// CreateVisitorRoleBinding) inside WithTx returns store.ErrAlreadyExists
// without aborting the enclosing transaction (on PostgreSQL, a raw
// unique-constraint violation raises SQLSTATE 25P02 and rolls back subsequent
// statements in the same transaction; ptone/scion#11520).
func TestCreateRoleBinding_DuplicateInTxDoesNotPoisonTransaction(t *testing.T) {
	ctx := context.Background()

	t.Run("system_role", func(t *testing.T) {
		cs := newTestCompositeStore(t)

		userID := uuid.NewString()
		require.NoError(t, cs.CreateUser(ctx, &store.User{
			ID:          userID,
			Email:       "dup-sys-rb-tx@example.com",
			DisplayName: "Dup Sys RB User",
			Role:        store.UserRoleAdmin,
			Status:      store.UserStatusActive,
			Created:     time.Now().UTC(),
		}))

		superRD, err := cs.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID:          uuid.NewString(),
			Name:        store.SystemRoleSuperAdmin,
			ScopeType:   store.RoleScopeSystem,
			System:      true,
			Permissions: []string{"*"},
		})
		require.NoError(t, err)

		viewerRD, err := cs.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID:          uuid.NewString(),
			Name:        store.SystemRoleHubViewer,
			ScopeType:   store.RoleScopeSystem,
			System:      true,
			Permissions: []string{"project.read"},
		})
		require.NoError(t, err)

		staleViewer, err := cs.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: viewerRD.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      userID,
			ScopeType:        store.RoleScopeSystem,
			CreatedBy:        store.SystemBackfillCreatedBy,
		})
		require.NoError(t, err)

		first, err := cs.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: superRD.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      userID,
			ScopeType:        store.RoleScopeSystem,
			CreatedBy:        store.SystemReconcileCreatedBy,
		})
		require.NoError(t, err)
		require.False(t, first.CreatedAt.IsZero(), "first create should populate CreatedAt")

		// Inside a transaction: duplicate CreateRoleBinding must return
		// ErrAlreadyExists without poisoning the transaction, so the following
		// DeleteRoleBinding succeeds and commits.
		err = cs.WithTx(ctx, func(tx store.Store) error {
			future := time.Now().UTC().Add(time.Hour)
			_, dupErr := tx.CreateRoleBinding(ctx, &store.RoleBinding{
				RoleDefinitionID: superRD.ID,
				PrincipalType:    store.RoleBindingPrincipalUser,
				PrincipalID:      userID,
				ScopeType:        store.RoleScopeSystem,
				CreatedBy:        store.AdminAPICreatedBy,
				ExpiresAt:        &future,
			})
			assert.ErrorIs(t, dupErr, store.ErrAlreadyExists)
			return tx.DeleteRoleBinding(ctx, staleViewer.ID)
		})
		require.NoError(t, err, "transaction must not be poisoned by duplicate system CreateRoleBinding")

		// Subsequent statement in the same tx must have committed.
		_, err = cs.GetRoleBinding(ctx, staleViewer.ID)
		assert.ErrorIs(t, err, store.ErrNotFound, "subsequent DeleteRoleBinding in the same tx must persist")

		// Original binding must remain completely intact and unmodified.
		got, err := cs.GetRoleBinding(ctx, first.ID)
		require.NoError(t, err)
		assert.Equal(t, first.ID, got.ID)
		assert.Equal(t, store.SystemReconcileCreatedBy, got.CreatedBy)
		assert.Nil(t, got.ExpiresAt)
		assert.True(t, first.CreatedAt.Equal(got.CreatedAt), "CreatedAt should round-trip identically (%v vs %v)", first.CreatedAt, got.CreatedAt)
	})

	t.Run("builtin_project_membership", func(t *testing.T) {
		cs := newTestCompositeStore(t)

		userID := uuid.NewString()
		require.NoError(t, cs.CreateUser(ctx, &store.User{
			ID:          userID,
			Email:       "dup-owner-rb-tx@example.com",
			DisplayName: "Dup Owner User",
			Role:        store.UserRoleMember,
			Status:      store.UserStatusActive,
			Created:     time.Now().UTC(),
		}))

		projectID := uuid.NewString()
		require.NoError(t, cs.CreateProject(ctx, &store.Project{
			ID:      projectID,
			Name:    "Dup Owner Project",
			Slug:    "dup-owner-project",
			Created: time.Now().UTC(),
			Updated: time.Now().UTC(),
		}))

		ownerRD, err := cs.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID:          uuid.NewString(),
			Name:        store.ProjectRoleOwner,
			ScopeType:   store.RoleScopeProject,
			System:      true,
			Permissions: []string{"project.read", "project.write"},
		})
		require.NoError(t, err)

		customRD, err := cs.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID:          uuid.NewString(),
			Name:        "custom-project-auditor",
			ScopeType:   store.RoleScopeProject,
			System:      false,
			Permissions: []string{"project.read"},
		})
		require.NoError(t, err)

		first, err := cs.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: ownerRD.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      userID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          projectID,
			CreatedBy:        "initial-owner",
		})
		require.NoError(t, err)

		var followUpID string
		err = cs.WithTx(ctx, func(tx store.Store) error {
			_, dupErr := tx.CreateRoleBinding(ctx, &store.RoleBinding{
				RoleDefinitionID: ownerRD.ID,
				PrincipalType:    store.RoleBindingPrincipalUser,
				PrincipalID:      userID,
				ScopeType:        store.RoleScopeProject,
				ScopeID:          projectID,
				CreatedBy:        "retry-owner",
			})
			assert.ErrorIs(t, dupErr, store.ErrAlreadyExists)
			assert.NotErrorIs(t, dupErr, store.ErrBuiltInMembershipConflict)

			followUp, cErr := tx.CreateRoleBinding(ctx, &store.RoleBinding{
				RoleDefinitionID: customRD.ID,
				PrincipalType:    store.RoleBindingPrincipalUser,
				PrincipalID:      userID,
				ScopeType:        store.RoleScopeProject,
				ScopeID:          projectID,
				CreatedBy:        "follow-up",
			})
			if cErr != nil {
				return cErr
			}
			followUpID = followUp.ID
			return nil
		})
		require.NoError(t, err, "transaction must not be poisoned by duplicate built-in project-owner CreateRoleBinding")

		require.NotEmpty(t, followUpID)
		_, err = cs.GetRoleBinding(ctx, followUpID)
		require.NoError(t, err, "follow-up CreateRoleBinding in the same tx must persist")

		got, err := cs.GetRoleBinding(ctx, first.ID)
		require.NoError(t, err)
		assert.Equal(t, "initial-owner", got.CreatedBy)
		assert.True(t, first.CreatedAt.Equal(got.CreatedAt))
	})

	t.Run("custom_project_role", func(t *testing.T) {
		cs := newTestCompositeStore(t)

		userID := uuid.NewString()
		require.NoError(t, cs.CreateUser(ctx, &store.User{
			ID:          userID,
			Email:       "dup-custom-rb-tx@example.com",
			DisplayName: "Dup Custom User",
			Role:        store.UserRoleMember,
			Status:      store.UserStatusActive,
			Created:     time.Now().UTC(),
		}))

		projectID := uuid.NewString()
		require.NoError(t, cs.CreateProject(ctx, &store.Project{
			ID:      projectID,
			Name:    "Dup Custom Project",
			Slug:    "dup-custom-project",
			Created: time.Now().UTC(),
			Updated: time.Now().UTC(),
		}))

		customRD1, err := cs.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID:          uuid.NewString(),
			Name:        "custom-role-1",
			ScopeType:   store.RoleScopeProject,
			System:      false,
			Permissions: []string{"project.read"},
		})
		require.NoError(t, err)

		customRD2, err := cs.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID:          uuid.NewString(),
			Name:        "custom-role-2",
			ScopeType:   store.RoleScopeProject,
			System:      false,
			Permissions: []string{"project.read"},
		})
		require.NoError(t, err)

		first, err := cs.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: customRD1.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      userID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          projectID,
			CreatedBy:        "seed",
		})
		require.NoError(t, err)

		var secondID string
		err = cs.WithTx(ctx, func(tx store.Store) error {
			_, dupErr := tx.CreateRoleBinding(ctx, &store.RoleBinding{
				RoleDefinitionID: customRD1.ID,
				PrincipalType:    store.RoleBindingPrincipalUser,
				PrincipalID:      userID,
				ScopeType:        store.RoleScopeProject,
				ScopeID:          projectID,
				CreatedBy:        "retry",
			})
			assert.ErrorIs(t, dupErr, store.ErrAlreadyExists)

			second, cErr := tx.CreateRoleBinding(ctx, &store.RoleBinding{
				RoleDefinitionID: customRD2.ID,
				PrincipalType:    store.RoleBindingPrincipalUser,
				PrincipalID:      userID,
				ScopeType:        store.RoleScopeProject,
				ScopeID:          projectID,
				CreatedBy:        "follow-up",
			})
			if cErr != nil {
				return cErr
			}
			secondID = second.ID
			return nil
		})
		require.NoError(t, err, "transaction must not be poisoned by duplicate custom CreateRoleBinding")

		_, err = cs.GetRoleBinding(ctx, secondID)
		require.NoError(t, err)

		got, err := cs.GetRoleBinding(ctx, first.ID)
		require.NoError(t, err)
		assert.Equal(t, "seed", got.CreatedBy)
	})

	t.Run("visitor_binding", func(t *testing.T) {
		cs := newTestCompositeStore(t)

		issuer := "https://issuer.example.com"
		fedEmail := "visitor-dup-tx@example.com"
		fedUser := &store.User{
			DisplayName:    "Visitor Dup User",
			Kind:           store.UserKindFederated,
			Status:         store.UserStatusActive,
			HomeIssuer:     &issuer,
			FederatedEmail: &fedEmail,
		}
		require.NoError(t, cs.CreateFederatedUser(ctx, fedUser))

		project1ID := uuid.NewString()
		require.NoError(t, cs.CreateProject(ctx, &store.Project{
			ID:      project1ID,
			Name:    "Visitor Project 1",
			Slug:    "visitor-project-1",
			Created: time.Now().UTC(),
			Updated: time.Now().UTC(),
		}))
		project2ID := uuid.NewString()
		require.NoError(t, cs.CreateProject(ctx, &store.Project{
			ID:      project2ID,
			Name:    "Visitor Project 2",
			Slug:    "visitor-project-2",
			Created: time.Now().UTC(),
			Updated: time.Now().UTC(),
		}))

		confersFalse := false
		_, err := cs.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID:                uuid.NewString(),
			Name:              store.ProjectRoleVisitor,
			ScopeType:         store.RoleScopeProject,
			System:            true,
			ConfersMembership: &confersFalse,
			Permissions:       []string{"project.read"},
		})
		require.NoError(t, err)

		first, err := cs.CreateVisitorRoleBinding(ctx, &store.RoleBinding{
			PrincipalType: store.RoleBindingPrincipalUser,
			PrincipalID:   fedUser.ID,
			ScopeType:     store.RoleScopeProject,
			ScopeID:       project1ID,
			CreatedBy:     "initial-grant",
		})
		require.NoError(t, err)

		var secondID string
		err = cs.WithTx(ctx, func(tx store.Store) error {
			_, dupErr := tx.CreateVisitorRoleBinding(ctx, &store.RoleBinding{
				PrincipalType: store.RoleBindingPrincipalUser,
				PrincipalID:   fedUser.ID,
				ScopeType:     store.RoleScopeProject,
				ScopeID:       project1ID,
				CreatedBy:     "retry-grant",
			})
			assert.ErrorIs(t, dupErr, store.ErrAlreadyExists)

			second, cErr := tx.CreateVisitorRoleBinding(ctx, &store.RoleBinding{
				PrincipalType: store.RoleBindingPrincipalUser,
				PrincipalID:   fedUser.ID,
				ScopeType:     store.RoleScopeProject,
				ScopeID:       project2ID,
				CreatedBy:     "second-grant",
			})
			if cErr != nil {
				return cErr
			}
			secondID = second.ID
			return nil
		})
		require.NoError(t, err, "transaction must not be poisoned by duplicate CreateVisitorRoleBinding")

		_, err = cs.GetRoleBinding(ctx, secondID)
		require.NoError(t, err)

		got, err := cs.GetRoleBinding(ctx, first.ID)
		require.NoError(t, err)
		assert.Equal(t, "initial-grant", got.CreatedBy)
	})
}

// TestCreateRoleBinding_NonDuplicateErrorsUnchanged verifies that conflict-safe
// duplicate handling still surfaces non-duplicate validation and conflict
// errors identically.
func TestCreateRoleBinding_NonDuplicateErrorsUnchanged(t *testing.T) {
	cs := newTestCompositeStore(t)
	ctx := context.Background()

	userID := uuid.NewString()
	require.NoError(t, cs.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       "nondup-rb@example.com",
		DisplayName: "NonDup User",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Created:     time.Now().UTC(),
	}))

	projectID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:      projectID,
		Name:    "NonDup Project",
		Slug:    "nondup-project",
		Created: time.Now().UTC(),
		Updated: time.Now().UTC(),
	}))

	ownerRD, err := cs.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          uuid.NewString(),
		Name:        store.ProjectRoleOwner,
		ScopeType:   store.RoleScopeProject,
		System:      true,
		Permissions: []string{"project.read", "project.write"},
	})
	require.NoError(t, err)

	memberRD, err := cs.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          uuid.NewString(),
		Name:        store.ProjectRoleMember,
		ScopeType:   store.RoleScopeProject,
		System:      true,
		Permissions: []string{"project.read"},
	})
	require.NoError(t, err)

	// Non-existent user must fail with ErrNotFound, not ErrAlreadyExists.
	_, err = cs.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      uuid.NewString(),
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	require.ErrorIs(t, err, store.ErrNotFound)

	// Scope mismatch must fail with ErrScopeMismatch.
	_, err = cs.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        "test",
	})
	require.ErrorIs(t, err, store.ErrScopeMismatch)

	// Different built-in membership role in same project must fail with
	// ErrBuiltInMembershipConflict, not ErrAlreadyExists.
	_, err = cs.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)

	_, err = cs.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: memberRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	require.ErrorIs(t, err, store.ErrBuiltInMembershipConflict)
}
