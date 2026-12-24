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
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIdentityLinkChallengeStore_CreateConsumeAndReplay(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewIdentityLinkChallengeStore(client)

	userID := uuid.New().String()
	initID := uuid.New().String()
	now := time.Now().UTC().Truncate(time.Microsecond)

	ch := &store.IdentityLinkChallenge{
		StateHash:            "state-hash-1",
		CSRFCookieHash:       "csrf-hash-1",
		UserID:               userID,
		InitiatingIdentityID: initID,
		SessionGeneration:    3,
		Purpose:              store.IdentityLinkPurposeLink,
		Provider:             "google",
		Nonce:                "nonce-secret-1",
		PKCEVerifier:         "pkce-verifier-1",
		RedirectAfter:        "/profile/settings",
		ExpiresAt:            now.Add(5 * time.Minute),
	}
	require.NoError(t, s.CreateIdentityLinkChallenge(ctx, ch))
	require.NotEmpty(t, ch.ID)

	// Wrong CSRF cookie fails closed without consuming.
	_, err := s.ConsumeIdentityLinkChallenge(ctx, "state-hash-1", "wrong-csrf", userID, store.IdentityLinkPurposeLink, now)
	require.ErrorIs(t, err, store.ErrNotFound)

	// Wrong user fails closed without consuming.
	_, err = s.ConsumeIdentityLinkChallenge(ctx, "state-hash-1", "csrf-hash-1", uuid.New().String(), store.IdentityLinkPurposeLink, now)
	require.ErrorIs(t, err, store.ErrNotFound)

	// Wrong purpose fails closed without consuming.
	_, err = s.ConsumeIdentityLinkChallenge(ctx, "state-hash-1", "csrf-hash-1", userID, store.IdentityLinkPurposeMergeVerify, now)
	require.ErrorIs(t, err, store.ErrNotFound)

	// Expired timestamp fails closed.
	_, err = s.ConsumeIdentityLinkChallenge(ctx, "state-hash-1", "csrf-hash-1", userID, store.IdentityLinkPurposeLink, now.Add(6*time.Minute))
	require.ErrorIs(t, err, store.ErrNotFound)

	// Valid consumption returns pre-clear nonce & pkce_verifier and marks consumed_at.
	consumed, err := s.ConsumeIdentityLinkChallenge(ctx, "state-hash-1", "csrf-hash-1", userID, store.IdentityLinkPurposeLink, now.Add(time.Minute))
	require.NoError(t, err)
	assert.Equal(t, ch.ID, consumed.ID)
	assert.Equal(t, "nonce-secret-1", consumed.Nonce)
	assert.Equal(t, "pkce-verifier-1", consumed.PKCEVerifier)
	assert.Equal(t, int64(3), consumed.SessionGeneration)
	assert.Equal(t, "/profile/settings", consumed.RedirectAfter)
	assert.Equal(t, initID, consumed.InitiatingIdentityID)
	require.NotNil(t, consumed.ConsumedAt)

	// Stored row has nonce and pkce_verifier cleared.
	row, err := client.IdentityLinkChallenge.Get(ctx, uuid.MustParse(ch.ID))
	require.NoError(t, err)
	assert.Empty(t, row.Nonce)
	assert.Empty(t, row.PkceVerifier)
	assert.NotNil(t, row.ConsumedAt)

	// Replay fails with ErrNotFound.
	_, err = s.ConsumeIdentityLinkChallenge(ctx, "state-hash-1", "csrf-hash-1", userID, store.IdentityLinkPurposeLink, now.Add(2*time.Minute))
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestIdentityLinkChallengeStore_ConcurrentSingleUse(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewIdentityLinkChallengeStore(client)

	userID := uuid.New().String()
	now := time.Now().UTC().Truncate(time.Microsecond)
	require.NoError(t, s.CreateIdentityLinkChallenge(ctx, &store.IdentityLinkChallenge{
		StateHash:         "state-race",
		CSRFCookieHash:    "csrf-race",
		UserID:            userID,
		SessionGeneration: 1,
		Purpose:           store.IdentityLinkPurposeLink,
		Provider:          "google",
		Nonce:             "nonce-race",
		PKCEVerifier:      "pkce-race",
		ExpiresAt:         now.Add(5 * time.Minute),
	}))

	const workers = 6
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		successes int
	)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ch, err := s.ConsumeIdentityLinkChallenge(ctx, "state-race", "csrf-race", userID, store.IdentityLinkPurposeLink, now.Add(time.Second))
			if err == nil && ch != nil {
				mu.Lock()
				successes++
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()
	assert.Equal(t, 1, successes, "exactly one concurrent consumer must succeed")
}

func TestIdentityLinkChallengeStore_DeleteExpired(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewIdentityLinkChallengeStore(client)

	userID := uuid.New().String()
	now := time.Now().UTC().Truncate(time.Microsecond)

	require.NoError(t, s.CreateIdentityLinkChallenge(ctx, &store.IdentityLinkChallenge{
		StateHash:         "expired-state",
		CSRFCookieHash:    "csrf-1",
		UserID:            userID,
		SessionGeneration: 1,
		Purpose:           store.IdentityLinkPurposeLink,
		Provider:          "google",
		ExpiresAt:         now.Add(-time.Minute),
	}))
	require.NoError(t, s.CreateIdentityLinkChallenge(ctx, &store.IdentityLinkChallenge{
		StateHash:         "active-state",
		CSRFCookieHash:    "csrf-2",
		UserID:            userID,
		SessionGeneration: 1,
		Purpose:           store.IdentityLinkPurposeLink,
		Provider:          "google",
		ExpiresAt:         now.Add(5 * time.Minute),
	}))

	deleted, err := s.DeleteExpiredIdentityLinkChallenges(ctx, now)
	require.NoError(t, err)
	assert.Equal(t, 1, deleted)

	// Active challenge still consumable.
	got, err := s.ConsumeIdentityLinkChallenge(ctx, "active-state", "csrf-2", userID, store.IdentityLinkPurposeLink, now)
	require.NoError(t, err)
	assert.Equal(t, "active-state", got.StateHash)
}

func TestExternalIdentityStore_TargetedLoginMetadataAndPrimary(t *testing.T) {
	ctx := context.Background()
	s := newTestExtIDStore(t)
	userID := seedUser(t, ctx, s, "alice@gmail.com")

	b1 := &store.ExternalIdentityBinding{
		ID:            uuid.New().String(),
		Provider:      "google",
		Issuer:        "https://accounts.google.com",
		Subject:       "sub-primary-1",
		UserID:        userID,
		Email:         "alice@gmail.com",
		EmailVerified: true,
		IsPrimary:     true,
	}
	b2 := &store.ExternalIdentityBinding{
		ID:            uuid.New().String(),
		Provider:      "google",
		Issuer:        "https://accounts.google.com",
		Subject:       "sub-secondary-2",
		UserID:        userID,
		Email:         "alice@corp.example",
		EmailVerified: true,
		IsPrimary:     false,
	}
	require.NoError(t, s.CreateExternalIdentity(ctx, b1))
	require.NoError(t, s.CreateExternalIdentity(ctx, b2))

	// Targeted login metadata update must NOT alter is_primary.
	loginAt := time.Now().UTC().Truncate(time.Microsecond)
	require.NoError(t, s.UpdateExternalIdentityLoginMetadata(ctx, b1.ID, true, "gmail.com", "Alice", "https://example.com/a.png", loginAt))
	got1, err := s.GetExternalIdentityByID(ctx, b1.ID)
	require.NoError(t, err)
	assert.True(t, got1.IsPrimary, "is_primary must remain true")
	assert.Equal(t, "Alice", got1.DisplayName)
	assert.Equal(t, "https://example.com/a.png", got1.AvatarURL)
	require.NotNil(t, got1.LastLoginAt)
	assert.True(t, got1.LastLoginAt.Equal(loginAt))

	// Switch primary via SetExternalIdentityPrimary.
	require.NoError(t, s.SetExternalIdentityPrimary(ctx, b1.ID, false))
	require.NoError(t, s.SetExternalIdentityPrimary(ctx, b2.ID, true))
	got1, err = s.GetExternalIdentityByID(ctx, b1.ID)
	require.NoError(t, err)
	got2, err := s.GetExternalIdentityByID(ctx, b2.ID)
	require.NoError(t, err)
	assert.False(t, got1.IsPrimary)
	assert.True(t, got2.IsPrimary)
}
