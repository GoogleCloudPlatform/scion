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

package entadapter_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/user"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSCIMTokenStore_CRUDAndLifecycle(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	now := time.Now().UTC().Truncate(time.Second)
	future := now.Add(24 * time.Hour)
	past := now.Add(-1 * time.Hour)

	activeTok := &store.SCIMToken{
		ID:        uuid.NewString(),
		Name:      "okta-prod",
		Prefix:    store.SCIMTokenPrefix + "abcd1234",
		KeyHash:   "hash-active-1",
		CreatedBy: "admin@example.com",
		Created:   now.Add(-2 * time.Minute),
		ExpiresAt: &future,
	}
	noExpiryTok := &store.SCIMToken{
		ID:        uuid.NewString(),
		Name:      "entra-no-expiry",
		Prefix:    store.SCIMTokenPrefix + "efgh5678",
		KeyHash:   "hash-no-expiry",
		CreatedBy: "admin@example.com",
		Created:   now.Add(-1 * time.Minute),
	}
	expiredTok := &store.SCIMToken{
		ID:        uuid.NewString(),
		Name:      "expired-token",
		Prefix:    store.SCIMTokenPrefix + "ijkl9012",
		KeyHash:   "hash-expired",
		CreatedBy: "admin@example.com",
		Created:   now.Add(-3 * time.Minute),
		ExpiresAt: &past,
	}

	require.NoError(t, cs.CreateSCIMToken(ctx, activeTok))
	require.NoError(t, cs.CreateSCIMToken(ctx, noExpiryTok))
	require.NoError(t, cs.CreateSCIMToken(ctx, expiredTok))

	// Duplicate key_hash is rejected with ErrAlreadyExists.
	dupHash := &store.SCIMToken{
		ID:      uuid.NewString(),
		Name:    "dup",
		Prefix:  store.SCIMTokenPrefix + "zzzz",
		KeyHash: "hash-active-1",
	}
	assert.ErrorIs(t, cs.CreateSCIMToken(ctx, dupHash), store.ErrAlreadyExists)

	// Get by ID and by Hash.
	got, err := cs.GetSCIMToken(ctx, activeTok.ID)
	require.NoError(t, err)
	assert.Equal(t, activeTok.Name, got.Name)
	assert.Equal(t, activeTok.KeyHash, got.KeyHash)
	assert.Equal(t, "admin@example.com", got.CreatedBy)

	// KeyHash must never serialize to JSON.
	rawJSON, err := json.Marshal(got)
	require.NoError(t, err)
	assert.NotContains(t, string(rawJSON), "hash-active-1")

	gotByHash, err := cs.GetSCIMTokenByHash(ctx, activeTok.KeyHash)
	require.NoError(t, err)
	assert.Equal(t, activeTok.ID, gotByHash.ID)

	_, err = cs.GetSCIMToken(ctx, "not-a-uuid")
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = cs.GetSCIMTokenByHash(ctx, "missing")
	assert.ErrorIs(t, err, store.ErrNotFound)

	// CountActiveSCIMTokens counts only non-revoked tokens that are non-expiring or expire in the future.
	activeCount, err := cs.CountActiveSCIMTokens(ctx, now)
	require.NoError(t, err)
	assert.Equal(t, 2, activeCount)

	// Advancing now past activeTok's ExpiresAt drops it from the active count deterministically.
	afterExpiryCount, err := cs.CountActiveSCIMTokens(ctx, future.Add(time.Second))
	require.NoError(t, err)
	assert.Equal(t, 1, afterExpiryCount)

	// TouchSCIMTokenLastUsed updates last_used.
	usedAt := now.Add(5 * time.Second)
	require.NoError(t, cs.TouchSCIMTokenLastUsed(ctx, activeTok.ID, usedAt))
	got, err = cs.GetSCIMToken(ctx, activeTok.ID)
	require.NoError(t, err)
	require.NotNil(t, got.LastUsed)
	assert.True(t, got.LastUsed.UTC().Equal(usedAt))

	// Revoke activeTok and verify CountActiveSCIMTokens drops and ListSCIMTokens filters it when includeRevoked=false.
	revokedAt := now.Add(10 * time.Second)
	revoked, err := cs.RevokeSCIMToken(ctx, activeTok.ID, "super@example.com", revokedAt)
	require.NoError(t, err)
	assert.True(t, revoked)
	got, err = cs.GetSCIMToken(ctx, activeTok.ID)
	require.NoError(t, err)
	assert.True(t, got.Revoked)
	assert.Equal(t, "super@example.com", got.RevokedBy)
	require.NotNil(t, got.RevokedAt)
	assert.True(t, got.RevokedAt.UTC().Equal(revokedAt))

	activeCount, err = cs.CountActiveSCIMTokens(ctx, now)
	require.NoError(t, err)
	assert.Equal(t, 1, activeCount)

	unrevoked, err := cs.ListSCIMTokens(ctx, false, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 2, unrevoked.TotalCount)
	assert.Empty(t, unrevoked.NextCursor)
	require.Len(t, unrevoked.Items, 2) // noExpiryTok + expiredTok (newest first)
	assert.Equal(t, noExpiryTok.ID, unrevoked.Items[0].ID)
	assert.Equal(t, expiredTok.ID, unrevoked.Items[1].ID)

	allTokens, err := cs.ListSCIMTokens(ctx, true, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 3, allTokens.TotalCount)
	assert.Empty(t, allTokens.NextCursor)
	require.Len(t, allTokens.Items, 3)

	// Delete removes the token permanently.
	require.NoError(t, cs.DeleteSCIMToken(ctx, activeTok.ID))
	_, err = cs.GetSCIMToken(ctx, activeTok.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.ErrorIs(t, cs.DeleteSCIMToken(ctx, activeTok.ID), store.ErrNotFound)
	_, err = cs.RevokeSCIMToken(ctx, activeTok.ID, "super@example.com", now)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestSCIMTokenStore_ListPaginationAndBounding(t *testing.T) {
	ctx := context.Background()
	cs := entadapter.NewCompositeStore(enttest.NewClient(t))
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	// Create 5 tokens with distinct timestamps (plus 1 revoked in the middle).
	ids := make([]string, 5)
	for i := 0; i < 5; i++ {
		tok := &store.SCIMToken{
			ID:      uuid.NewString(),
			Name:    "tok-" + string(rune('a'+i)),
			Prefix:  store.SCIMTokenPrefix + "page" + string(rune('0'+i)),
			KeyHash: "hash-page-" + string(rune('a'+i)),
			Created: base.Add(time.Duration(i) * time.Minute),
			Revoked: i == 2,
		}
		require.NoError(t, cs.CreateSCIMToken(ctx, tok))
		ids[i] = tok.ID
	}

	// Paginate includeRevoked=true with limit=2 across 3 pages (newest first: 4,3,2,1,0).
	var seen []string
	cursor := ""
	for page := 0; page < 5; page++ {
		res, err := cs.ListSCIMTokens(ctx, true, store.ListOptions{Limit: 2, Cursor: cursor})
		require.NoError(t, err)
		assert.Equal(t, 5, res.TotalCount)
		for _, item := range res.Items {
			seen = append(seen, item.ID)
		}
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	assert.Equal(t, []string{ids[4], ids[3], ids[2], ids[1], ids[0]}, seen)

	// Paginate includeRevoked=false with limit=2 (excludes ids[2]).
	seen = nil
	cursor = ""
	for page := 0; page < 5; page++ {
		res, err := cs.ListSCIMTokens(ctx, false, store.ListOptions{Limit: 2, Cursor: cursor})
		require.NoError(t, err)
		assert.Equal(t, 4, res.TotalCount)
		for _, item := range res.Items {
			seen = append(seen, item.ID)
		}
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	assert.Equal(t, []string{ids[4], ids[3], ids[1], ids[0]}, seen)

	// Over-limit request is clamped rather than failing.
	clamped, err := cs.ListSCIMTokens(ctx, true, store.ListOptions{Limit: 9999})
	require.NoError(t, err)
	assert.Equal(t, 5, clamped.TotalCount)
	assert.Len(t, clamped.Items, 5)
	assert.Empty(t, clamped.NextCursor)

	// Malformed or unknown cursor returns ErrInvalidCursor.
	_, err = cs.ListSCIMTokens(ctx, true, store.ListOptions{Cursor: "not-a-uuid"})
	assert.ErrorIs(t, err, store.ErrInvalidCursor)
	_, err = cs.ListSCIMTokens(ctx, true, store.ListOptions{Cursor: uuid.NewString()})
	assert.ErrorIs(t, err, store.ErrInvalidCursor)
}

// RevokeSCIMToken revokes a token once: the update is conditional on the
// token not being revoked yet, so a second (or racing) revocation reports
// revoked=false and leaves revoked_at and revoked_by unchanged.
func TestSCIMTokenStore_RevokeOnce(t *testing.T) {
	ctx := context.Background()
	cs := entadapter.NewCompositeStore(enttest.NewClient(t))
	tok := &store.SCIMToken{ID: uuid.NewString(), Name: "okta", Prefix: store.SCIMTokenPrefix + "once", KeyHash: "hash-revoke-once"}
	require.NoError(t, cs.CreateSCIMToken(ctx, tok))

	first := time.Now().UTC().Truncate(time.Second)
	revoked, err := cs.RevokeSCIMToken(ctx, tok.ID, "first@example.com", first)
	require.NoError(t, err)
	assert.True(t, revoked, "the first revocation changes the token")

	revoked, err = cs.RevokeSCIMToken(ctx, tok.ID, "second@example.com", first.Add(time.Hour))
	require.NoError(t, err)
	assert.False(t, revoked, "a second revocation reports the token already revoked")
	got, err := cs.GetSCIMToken(ctx, tok.ID)
	require.NoError(t, err)
	assert.True(t, got.Revoked)
	require.NotNil(t, got.RevokedAt)
	assert.True(t, got.RevokedAt.Equal(first), "revoked_at is unchanged: %v", *got.RevokedAt)
	assert.Equal(t, "first@example.com", got.RevokedBy, "revoked_by is unchanged")

	_, err = cs.RevokeSCIMToken(ctx, uuid.NewString(), "x@example.com", first)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestUserAndGroupSCIMExternalID_NullCoexistenceAndHumanOnlyFilter(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	// Multiple non-SCIM users with empty/whitespace SCIMExternalID must coexist (stored as SQL NULL).
	u1 := &store.User{
		ID:             uuid.NewString(),
		Email:          "plain1@example.com",
		DisplayName:    "Plain 1",
		Role:           store.UserRoleMember,
		Status:         store.UserStatusActive,
		SCIMExternalID: "",
	}
	u2 := &store.User{
		ID:             uuid.NewString(),
		Email:          "plain2@example.com",
		DisplayName:    "Plain 2",
		Role:           store.UserRoleMember,
		Status:         store.UserStatusActive,
		SCIMExternalID: "   ",
	}
	require.NoError(t, cs.CreateUser(ctx, u1))
	require.NoError(t, cs.CreateUser(ctx, u2))

	// SCIM-managed human user with trimmed external ID.
	scimUser := &store.User{
		ID:             uuid.NewString(),
		Email:          "alice@example.com",
		DisplayName:    "Alice",
		Role:           store.UserRoleMember,
		Status:         store.UserStatusActive,
		SCIMExternalID: "  ext-user-1  ",
		SCIMManaged:    true,
	}
	require.NoError(t, cs.CreateUser(ctx, scimUser))
	assert.Equal(t, "ext-user-1", scimUser.SCIMExternalID)

	found, err := cs.GetUserBySCIMExternalID(ctx, "ext-user-1")
	require.NoError(t, err)
	assert.Equal(t, scimUser.ID, found.ID)
	assert.True(t, found.SCIMManaged)

	// Empty lookup always returns ErrNotFound.
	_, err = cs.GetUserBySCIMExternalID(ctx, "   ")
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Duplicate non-empty SCIMExternalID is rejected with ErrAlreadyExists.
	dupUser := &store.User{
		ID:             uuid.NewString(),
		Email:          "bob@example.com",
		DisplayName:    "Bob",
		Role:           store.UserRoleMember,
		Status:         store.UserStatusActive,
		SCIMExternalID: "ext-user-1",
	}
	assert.ErrorIs(t, cs.CreateUser(ctx, dupUser), store.ErrAlreadyExists)

	// Clearing SCIMExternalID via UpdateUser stores SQL NULL so another user can take it,
	// and updates User.Updated.
	scimUser.SCIMExternalID = ""
	scimUser.SCIMManaged = false
	require.NoError(t, cs.UpdateUser(ctx, scimUser))
	reloaded, err := cs.GetUser(ctx, scimUser.ID)
	require.NoError(t, err)
	assert.Empty(t, reloaded.SCIMExternalID)
	assert.False(t, reloaded.SCIMManaged)
	require.NotNil(t, reloaded.Updated)

	// Reassigning the freed externalId succeeds.
	require.NoError(t, cs.CreateUser(ctx, dupUser))

	// SCIM identity is human-only: the store refuses a SCIM externalId or
	// the managed flag on a federated account or a hub-issued test identity,
	// on create and on update.
	issuer := "https://idp.example.com"
	fedEmail := "fed@example.com"
	newFedUser := func() *store.User {
		return &store.User{
			ID:             uuid.NewString(),
			DisplayName:    "Fed",
			Role:           store.UserRoleViewer,
			Status:         store.UserStatusActive,
			Kind:           store.UserKindFederated,
			FederatedEmail: &fedEmail,
			HomeIssuer:     &issuer,
		}
	}
	fedUser := newFedUser()
	fedUser.SCIMExternalID = "ext-fed-1"
	assert.ErrorIs(t, cs.CreateFederatedUser(ctx, fedUser), store.ErrInvalidInput)
	fedUser = newFedUser()
	fedUser.SCIMManaged = true
	assert.ErrorIs(t, cs.CreateFederatedUser(ctx, fedUser), store.ErrInvalidInput)

	exp := time.Now().UTC().Add(time.Hour)
	issuedBy := u1.ID
	newFixtureUser := func(n string) *store.User {
		return &store.User{
			ID:          uuid.NewString(),
			Email:       "fixture" + n + "@" + store.TestFixtureEmailDomain,
			DisplayName: "Fixture",
			Role:        store.UserRoleMember,
			Status:      store.UserStatusActive,
			Kind:        store.UserKindTestFixture,
			ExpiresAt:   &exp,
			IssuedBy:    &issuedBy,
		}
	}
	fixUser := newFixtureUser("1")
	fixUser.SCIMExternalID = "ext-fixture-1"
	assert.ErrorIs(t, cs.CreateTestFixtureUser(ctx, fixUser), store.ErrInvalidInput)
	fixUser = newFixtureUser("2")
	fixUser.SCIMManaged = true
	assert.ErrorIs(t, cs.CreateTestFixtureUser(ctx, fixUser), store.ErrInvalidInput)

	fedUser = newFedUser()
	require.NoError(t, cs.CreateFederatedUser(ctx, fedUser))
	fixUser = newFixtureUser("3")
	require.NoError(t, cs.CreateTestFixtureUser(ctx, fixUser))
	for _, id := range []string{fedUser.ID, fixUser.ID} {
		row, err := cs.GetUser(ctx, id)
		require.NoError(t, err)
		row.SCIMExternalID = "ext-non-human"
		assert.ErrorIs(t, cs.UpdateUser(ctx, row), store.ErrInvalidInput, "%s row", row.Kind)
		row.SCIMExternalID = ""
		row.SCIMManaged = true
		assert.ErrorIs(t, cs.UpdateUser(ctx, row), store.ErrInvalidInput, "%s row", row.Kind)
		row.SCIMManaged = false
		require.NoError(t, cs.UpdateUser(ctx, row), "%s row without SCIM fields", row.Kind)
	}
	_, err = cs.GetUserBySCIMExternalID(ctx, "ext-non-human")
	assert.ErrorIs(t, err, store.ErrNotFound)

	// The unique index on scim_external_id covers human rows only: a raw
	// non-human row (which the store refuses to write) does not collide
	// with a human row's externalId.
	require.NoError(t, client.User.Create().
		SetID(uuid.New()).
		SetEmail("raw-fed@example.com").
		SetDisplayName("Raw Fed").
		SetKind(user.KindFederated).
		SetHomeIssuer(issuer).
		SetFederatedEmail("raw-fed@example.com").
		SetScimExternalID("ext-user-1").
		Exec(ctx))
	found, err = cs.GetUserBySCIMExternalID(ctx, "ext-user-1")
	require.NoError(t, err)
	assert.Equal(t, dupUser.ID, found.ID)

	// Groups: multiple NULL scim_external_id rows coexist, unique non-empty enforced, clearing works.
	g1 := &store.Group{ID: uuid.NewString(), Name: "G1", Slug: "g1", SCIMExternalID: ""}
	g2 := &store.Group{ID: uuid.NewString(), Name: "G2", Slug: "g2", SCIMExternalID: "  "}
	require.NoError(t, cs.CreateGroup(ctx, g1))
	require.NoError(t, cs.CreateGroup(ctx, g2))

	scimGroup := &store.Group{
		ID:             uuid.NewString(),
		Name:           "Engineering",
		Slug:           "engineering",
		SCIMExternalID: "  ext-group-1  ",
		SCIMManaged:    true,
	}
	require.NoError(t, cs.CreateGroup(ctx, scimGroup))
	assert.Equal(t, "ext-group-1", scimGroup.SCIMExternalID)

	foundGroup, err := cs.GetGroupBySCIMExternalID(ctx, "ext-group-1")
	require.NoError(t, err)
	assert.Equal(t, scimGroup.ID, foundGroup.ID)
	assert.True(t, foundGroup.SCIMManaged)

	_, err = cs.GetGroupBySCIMExternalID(ctx, "")
	assert.ErrorIs(t, err, store.ErrNotFound)

	dupGroup := &store.Group{
		ID:             uuid.NewString(),
		Name:           "Eng 2",
		Slug:           "eng-2",
		SCIMExternalID: "ext-group-1",
	}
	assert.ErrorIs(t, cs.CreateGroup(ctx, dupGroup), store.ErrAlreadyExists)

	scimGroup.SCIMExternalID = ""
	scimGroup.SCIMManaged = false
	require.NoError(t, cs.UpdateGroup(ctx, scimGroup))
	reloadedGroup, err := cs.GetGroup(ctx, scimGroup.ID)
	require.NoError(t, err)
	assert.Empty(t, reloadedGroup.SCIMExternalID)
	assert.False(t, reloadedGroup.SCIMManaged)

	require.NoError(t, cs.CreateGroup(ctx, dupGroup))
}

// Every UpdateUser stamps updated with the time of the write, whatever the
// caller sends, so a read-modify-write round trip (which carries the value
// it read back) does not freeze it; create stamps it too.
func TestUserUpdated_AdvancesOnEveryWrite(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	u := &store.User{
		ID:          uuid.NewString(),
		Email:       "updated@example.com",
		DisplayName: "Updated",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, cs.CreateUser(ctx, u))
	created, err := cs.GetUser(ctx, u.ID)
	require.NoError(t, err)
	require.NotNil(t, created.Updated, "create stamps updated")
	prev := *created.Updated

	for i, name := range []string{"first", "second"} {
		time.Sleep(10 * time.Millisecond)
		row, err := cs.GetUser(ctx, u.ID)
		require.NoError(t, err)
		row.DisplayName = name
		require.NoError(t, cs.UpdateUser(ctx, row))
		got, err := cs.GetUser(ctx, u.ID)
		require.NoError(t, err)
		require.NotNil(t, got.Updated)
		assert.True(t, got.Updated.After(prev), "update %d: updated %v must be after %v", i+1, *got.Updated, prev)
		prev = *got.Updated
	}

	// A value the caller sets is not stored.
	time.Sleep(10 * time.Millisecond)
	row, err := cs.GetUser(ctx, u.ID)
	require.NoError(t, err)
	stale := time.Unix(0, 0).UTC()
	row.Updated = &stale
	require.NoError(t, cs.UpdateUser(ctx, row))
	got, err := cs.GetUser(ctx, u.ID)
	require.NoError(t, err)
	require.NotNil(t, got.Updated)
	assert.True(t, got.Updated.After(prev), "updated %v must be after %v", *got.Updated, prev)
}

func TestLockGroupRow_FoundAndNotFound(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	grp := &store.Group{
		ID:        uuid.NewString(),
		Name:      "Lock Target",
		Slug:      "lock-target",
		GroupType: store.GroupTypeExplicit,
	}
	require.NoError(t, cs.CreateGroup(ctx, grp))

	err := cs.WithTx(ctx, func(tx store.Store) error {
		return tx.LockGroupRow(ctx, grp.ID)
	})
	require.NoError(t, err)

	err = cs.WithTx(ctx, func(tx store.Store) error {
		return tx.LockGroupRow(ctx, uuid.NewString())
	})
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestListUsers_DeterministicIDTieBreakerAndSkipTotalCount(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	// Create 3 users with identical Created timestamps and known lexicographic UUID order.
	ts := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	ids := []string{
		"00000000-0000-4000-8000-000000000003",
		"00000000-0000-4000-8000-000000000001",
		"00000000-0000-4000-8000-000000000002",
	}
	for i, id := range ids {
		require.NoError(t, cs.CreateUser(ctx, &store.User{
			ID:          id,
			Email:       "tie-" + id[len(id)-1:] + "@example.com",
			DisplayName: "Same Name",
			Role:        store.UserRoleMember,
			Status:      store.UserStatusActive,
			Created:     ts,
		}), "create user %d", i)
	}

	// SkipTotalCount=true omits total count (0) while preserving deterministic ByID order across pages.
	page1, err := cs.ListUsers(ctx, store.UserFilter{}, store.ListOptions{
		Limit:          2,
		SkipTotalCount: true,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, page1.TotalCount)
	require.Len(t, page1.Items, 2)
	require.NotEmpty(t, page1.NextCursor)

	page2, err := cs.ListUsers(ctx, store.UserFilter{}, store.ListOptions{
		Limit:          2,
		Cursor:         page1.NextCursor,
		SkipTotalCount: true,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, page2.TotalCount)
	require.Len(t, page2.Items, 1)
	assert.Empty(t, page2.NextCursor)

	gotOrder := []string{page1.Items[0].ID, page1.Items[1].ID, page2.Items[0].ID}
	assert.Equal(t, []string{
		"00000000-0000-4000-8000-000000000001",
		"00000000-0000-4000-8000-000000000002",
		"00000000-0000-4000-8000-000000000003",
	}, gotOrder, "identical timestamps must break ties deterministically by ascending ID")

	// SkipTotalCount=false still populates TotalCount.
	withTotal, err := cs.ListUsers(ctx, store.UserFilter{}, store.ListOptions{Limit: 1})
	require.NoError(t, err)
	assert.Equal(t, 3, withTotal.TotalCount)
}
