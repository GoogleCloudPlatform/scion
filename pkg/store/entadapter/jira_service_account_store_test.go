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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestJiraServiceAccountStore_CRUDAndLookup(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)
	ctx := context.Background()

	keySetAt := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	readKeySetAt := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	checkedAt := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	mcpOK := true
	mcpReadOK := false

	sa := &store.JiraServiceAccount{
		Name:              "eng-agents",
		ClientID:          "client-1",
		AccountID:         "712020:acct-1",
		DisplayName:       "Eng Agents",
		GrantedScopes:     []string{"read:jira-work", "write:jira-work", "read:jira-user"},
		MCPKeyPresent:     true,
		MCPReadKeyPresent: true,
		MCPKeySetAt:       &keySetAt,
		MCPReadKeySetAt:   &readKeySetAt,
		Status: store.JiraServiceAccountStatus{
			State:        store.JiraASAStateOK,
			CheckedAt:    &checkedAt,
			MCPOK:        &mcpOK,
			MCPReadOK:    &mcpReadOK,
			MCPErrorCode: "mcp_api_token_auth_disabled",
		},
		CreatedBy: "admin@example.com",
	}

	require.NoError(t, s.CreateJiraServiceAccount(ctx, sa))
	require.NotEmpty(t, sa.ID)
	require.False(t, sa.Created.IsZero())
	require.False(t, sa.Updated.IsZero())

	got, err := s.GetJiraServiceAccount(ctx, sa.ID)
	require.NoError(t, err)
	assert.Equal(t, sa.ID, got.ID)
	assert.Equal(t, "eng-agents", got.Name)
	assert.Equal(t, "client-1", got.ClientID)
	assert.Equal(t, "712020:acct-1", got.AccountID)
	assert.Equal(t, "Eng Agents", got.DisplayName)
	assert.Equal(t, []string{"read:jira-work", "write:jira-work", "read:jira-user"}, got.GrantedScopes)
	assert.True(t, got.MCPKeyPresent)
	assert.True(t, got.MCPReadKeyPresent)
	require.NotNil(t, got.MCPKeySetAt)
	assert.True(t, got.MCPKeySetAt.Equal(keySetAt))
	require.NotNil(t, got.MCPReadKeySetAt)
	assert.True(t, got.MCPReadKeySetAt.Equal(readKeySetAt))
	assert.Equal(t, store.JiraASAStateOK, got.Status.State)
	require.NotNil(t, got.Status.CheckedAt)
	assert.True(t, got.Status.CheckedAt.Equal(checkedAt))
	require.NotNil(t, got.Status.MCPOK)
	assert.True(t, *got.Status.MCPOK)
	require.NotNil(t, got.Status.MCPReadOK)
	assert.False(t, *got.Status.MCPReadOK)
	assert.Equal(t, "mcp_api_token_auth_disabled", got.Status.MCPErrorCode)
	assert.Equal(t, "admin@example.com", got.CreatedBy)

	byName, err := s.GetJiraServiceAccountByName(ctx, "eng-agents")
	require.NoError(t, err)
	assert.Equal(t, sa.ID, byName.ID)

	byAcct, err := s.GetJiraServiceAccountByAccountID(ctx, "712020:acct-1")
	require.NoError(t, err)
	assert.Equal(t, sa.ID, byAcct.ID)

	// Create a second ASA to verify alphabetical ordering in List.
	sa2 := &store.JiraServiceAccount{
		Name:      "alpha-agents",
		ClientID:  "client-2",
		AccountID: "712020:acct-2",
	}
	require.NoError(t, s.CreateJiraServiceAccount(ctx, sa2))

	list, err := s.ListJiraServiceAccounts(ctx)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, "alpha-agents", list[0].Name)
	assert.Equal(t, "eng-agents", list[1].Name)

	// Delete and verify NotFound.
	require.NoError(t, s.DeleteJiraServiceAccount(ctx, sa.ID))
	_, err = s.GetJiraServiceAccount(ctx, sa.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.ErrorIs(t, s.DeleteJiraServiceAccount(ctx, sa.ID), store.ErrNotFound)
	_, err = s.GetJiraServiceAccountByName(ctx, "eng-agents")
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = s.GetJiraServiceAccountByAccountID(ctx, "712020:acct-1")
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestJiraServiceAccountStore_UniquenessConflicts(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)
	ctx := context.Background()

	sa1 := &store.JiraServiceAccount{
		Name:      "pool-one",
		ClientID:  "cid-1",
		AccountID: "acct-1",
	}
	require.NoError(t, s.CreateJiraServiceAccount(ctx, sa1))

	// Duplicate name -> ErrJiraServiceAccountNameConflict (which wraps ErrAlreadyExists).
	dupName := &store.JiraServiceAccount{
		Name:      "pool-one",
		ClientID:  "cid-2",
		AccountID: "acct-2",
	}
	err := s.CreateJiraServiceAccount(ctx, dupName)
	assert.ErrorIs(t, err, store.ErrJiraServiceAccountNameConflict)
	assert.ErrorIs(t, err, store.ErrAlreadyExists)

	// Duplicate account_id -> ErrJiraServiceAccountAccountIDConflict (which wraps ErrAlreadyExists).
	dupAcct := &store.JiraServiceAccount{
		Name:      "pool-two",
		ClientID:  "cid-2",
		AccountID: "acct-1",
	}
	err = s.CreateJiraServiceAccount(ctx, dupAcct)
	assert.ErrorIs(t, err, store.ErrJiraServiceAccountAccountIDConflict)
	assert.ErrorIs(t, err, store.ErrAlreadyExists)

	// Create second distinct ASA, then attempt colliding renames / account_id updates.
	sa2 := &store.JiraServiceAccount{
		Name:      "pool-two",
		ClientID:  "cid-2",
		AccountID: "acct-2",
	}
	require.NoError(t, s.CreateJiraServiceAccount(ctx, sa2))

	sa2NameConflict := *sa2
	sa2NameConflict.Name = "pool-one"
	err = s.UpdateJiraServiceAccount(ctx, &sa2NameConflict, sa2.Updated)
	assert.ErrorIs(t, err, store.ErrJiraServiceAccountNameConflict)
}

func TestJiraServiceAccountStore_OptimisticConcurrency(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)
	ctx := context.Background()

	t0 := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	sa := &store.JiraServiceAccount{
		Name:          "pool-cas",
		ClientID:      "cid-1",
		AccountID:     "acct-cas",
		DisplayName:   "Original Display",
		GrantedScopes: []string{"read:jira-work"},
		Status: store.JiraServiceAccountStatus{
			State:     store.JiraASAStateOK,
			CheckedAt: &t0,
		},
	}
	require.NoError(t, s.CreateJiraServiceAccount(ctx, sa))
	v1Updated := sa.Updated

	// First update succeeds, advances Updated, and leaves status/display_name/granted_scopes untouched.
	sa.Name = "pool-cas-v2"
	sa.ClientID = "cid-2"
	sa.DisplayName = "Ignored Display"
	sa.GrantedScopes = []string{"ignored:scope"}
	sa.Status = store.JiraServiceAccountStatus{State: store.JiraASAStateAuthFailed}
	sa.MCPKeyPresent = true
	now := time.Now().UTC().Truncate(time.Microsecond)
	sa.MCPKeySetAt = &now
	require.NoError(t, s.UpdateJiraServiceAccount(ctx, sa, v1Updated))
	assert.True(t, sa.Updated.After(v1Updated), "Updated must advance on write")

	// Stale update using v1Updated must fail with ErrVersionConflict.
	stale := *sa
	stale.Name = "pool-cas-stale"
	err := s.UpdateJiraServiceAccount(ctx, &stale, v1Updated)
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	// Confirm the row holds the committed config edit and preserved status/display_name/granted_scopes.
	got, err := s.GetJiraServiceAccount(ctx, sa.ID)
	require.NoError(t, err)
	assert.Equal(t, "pool-cas-v2", got.Name)
	assert.Equal(t, "cid-2", got.ClientID)
	assert.Equal(t, "Original Display", got.DisplayName)
	assert.Equal(t, []string{"read:jira-work"}, got.GrantedScopes)
	assert.Equal(t, store.JiraASAStateOK, got.Status.State)
	require.NotNil(t, got.Status.CheckedAt)
	assert.True(t, got.Status.CheckedAt.Equal(t0))

	// Clearing optional timestamps works with the current Updated.
	got.MCPKeyPresent = false
	got.MCPKeySetAt = nil
	require.NoError(t, s.UpdateJiraServiceAccount(ctx, got, got.Updated))
	reloaded, err := s.GetJiraServiceAccount(ctx, sa.ID)
	require.NoError(t, err)
	assert.False(t, reloaded.MCPKeyPresent)
	assert.Nil(t, reloaded.MCPKeySetAt)

	// Missing row returns ErrNotFound.
	missing := *sa
	missing.ID = "00000000-0000-0000-0000-000000000999"
	err = s.UpdateJiraServiceAccount(ctx, &missing, v1Updated)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestJiraServiceAccountStore_UpdateStatusMonotonicGuard(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)
	ctx := context.Background()

	sa := &store.JiraServiceAccount{
		Name:        "pool-status",
		ClientID:    "cid-status",
		AccountID:   "acct-status",
		DisplayName: "Initial Name",
		Status: store.JiraServiceAccountStatus{
			State: store.JiraASAStateUnverified,
		},
	}
	require.NoError(t, s.CreateJiraServiceAccount(ctx, sa))
	initialUpdated := sa.Updated

	t1 := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(1 * time.Minute)
	t0 := t1.Add(-1 * time.Minute)

	// First status write with nil stored checked_at succeeds.
	newDisplay := "Verified Name"
	newScopes := []string{"read:jira-work", "read:jira-user"}
	applied, err := s.UpdateJiraServiceAccountStatus(ctx, sa.ID, store.JiraServiceAccountStatusUpdate{
		Status: store.JiraServiceAccountStatus{
			State: store.JiraASAStateOK,
		},
		CheckedAt:     t1,
		DisplayName:   &newDisplay,
		GrantedScopes: &newScopes,
	})
	require.NoError(t, err)
	assert.True(t, applied)

	got, err := s.GetJiraServiceAccount(ctx, sa.ID)
	require.NoError(t, err)
	assert.Equal(t, store.JiraASAStateOK, got.Status.State)
	assert.Equal(t, "Verified Name", got.DisplayName)
	assert.Equal(t, newScopes, got.GrantedScopes)
	require.NotNil(t, got.Status.CheckedAt)
	assert.True(t, got.Status.CheckedAt.Equal(t1))
	// Status-only update preserves Updated so admin config edits don't 409.
	assert.True(t, got.Updated.Equal(initialUpdated))

	// Equal checked_at is a no-op (applied=false, err=nil).
	applied, err = s.UpdateJiraServiceAccountStatus(ctx, sa.ID, store.JiraServiceAccountStatusUpdate{
		Status: store.JiraServiceAccountStatus{
			State:         store.JiraASAStateAuthFailed,
			LastErrorCode: "asa_auth_failed",
		},
		CheckedAt: t1,
	})
	require.NoError(t, err)
	assert.False(t, applied)

	// Older checked_at is a no-op (applied=false, err=nil).
	applied, err = s.UpdateJiraServiceAccountStatus(ctx, sa.ID, store.JiraServiceAccountStatusUpdate{
		Status: store.JiraServiceAccountStatus{
			State:         store.JiraASAStateAuthFailed,
			LastErrorCode: "asa_auth_failed",
		},
		CheckedAt: t0,
	})
	require.NoError(t, err)
	assert.False(t, applied)

	// Stored state is unchanged.
	got, err = s.GetJiraServiceAccount(ctx, sa.ID)
	require.NoError(t, err)
	assert.Equal(t, store.JiraASAStateOK, got.Status.State)
	assert.Empty(t, got.Status.LastErrorCode)

	// Newer checked_at succeeds.
	applied, err = s.UpdateJiraServiceAccountStatus(ctx, sa.ID, store.JiraServiceAccountStatusUpdate{
		Status: store.JiraServiceAccountStatus{
			State:         store.JiraASAStateAuthFailed,
			LastErrorCode: "asa_auth_failed",
		},
		CheckedAt: t2,
	})
	require.NoError(t, err)
	assert.True(t, applied)

	got, err = s.GetJiraServiceAccount(ctx, sa.ID)
	require.NoError(t, err)
	assert.Equal(t, store.JiraASAStateAuthFailed, got.Status.State)
	assert.Equal(t, "asa_auth_failed", got.Status.LastErrorCode)
	require.NotNil(t, got.Status.CheckedAt)
	assert.True(t, got.Status.CheckedAt.Equal(t2))

	// Zero checked_at returns ErrInvalidInput.
	_, err = s.UpdateJiraServiceAccountStatus(ctx, sa.ID, store.JiraServiceAccountStatusUpdate{
		Status: store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	})
	assert.ErrorIs(t, err, store.ErrInvalidInput)

	// Missing ASA returns ErrNotFound.
	_, err = s.UpdateJiraServiceAccountStatus(ctx, "00000000-0000-0000-0000-000000000999", store.JiraServiceAccountStatusUpdate{
		Status:    store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
		CheckedAt: t2,
	})
	assert.ErrorIs(t, err, store.ErrNotFound)
}
