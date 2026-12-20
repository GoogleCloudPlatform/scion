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
	"fmt"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAgentCredentialStore_PurgeExpiredAgentCredentials_CutoffAndPreservation(t *testing.T) {
	s := NewAgentCredentialStore(enttest.NewClient(t))
	ctx := context.Background()

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-24 * time.Hour)
	projectID := uuid.NewString()
	agentID := uuid.NewString()

	mk := func(jtiHash, runID string, issuedAt, expiresAt time.Time) *store.AgentCredential {
		c := &store.AgentCredential{
			AgentID:      agentID,
			ProjectID:    projectID,
			TokenJTIHash: jtiHash,
			RunID:        runID,
			IssuedAt:     issuedAt,
			ExpiresAt:    expiresAt,
		}
		require.NoError(t, s.CreateAgentCredential(ctx, c))
		return c
	}

	// 1. Expired strictly before cutoff (unrevoked) -> purged.
	expiredPastCutoff := mk("jti-expired-past-cutoff", "run-expired-old", now.Add(-48*time.Hour), cutoff.Add(-time.Second))

	// 2. Expired strictly before cutoff (revoked) -> purged.
	revokedPastCutoff := mk("jti-revoked-past-cutoff", "run-revoked-old", now.Add(-48*time.Hour), cutoff.Add(-time.Hour))
	require.NoError(t, s.RevokeAgentCredential(ctx, revokedPastCutoff.ID, "system", "agent_deleted"))

	// 3. Expired exactly at cutoff -> preserved (strict < cutoff).
	atExactCutoff := mk("jti-at-exact-cutoff", "run-exact-cutoff", now.Add(-34*time.Hour), cutoff)

	// 4. Expired within the 24h grace window -> preserved (including HasAgentCredentialForRun).
	expiredWithinGrace := mk("jti-expired-within-grace", "run-within-grace", now.Add(-20*time.Hour), now.Add(-12*time.Hour))

	// 5. Revoked and expired within the 24h grace window -> preserved.
	revokedWithinGrace := mk("jti-revoked-within-grace", "run-revoked-grace", now.Add(-20*time.Hour), now.Add(-time.Hour))
	require.NoError(t, s.RevokeAgentCredential(ctx, revokedWithinGrace.ID, "system", "refreshed"))

	// 6. Revoked but still unexpired (e.g., soft-deleted agent) -> preserved.
	revokedUnexpired := mk("jti-revoked-unexpired", "run-revoked-active", now.Add(-time.Hour), now.Add(9*time.Hour))
	require.NoError(t, s.RevokeAgentCredential(ctx, revokedUnexpired.ID, "system", "agent_deleted"))

	// 7. Active with old issued_at and old last_seen_at -> preserved (strictly expires_at predicate).
	activeOldIssued := mk("jti-active-old-issued", "run-active-old", now.Add(-72*time.Hour), now.Add(time.Hour))
	require.NoError(t, s.UpdateAgentCredentialLastSeen(ctx, activeOldIssued.ID, now.Add(-48*time.Hour)))

	purged, err := s.PurgeExpiredAgentCredentials(ctx, cutoff, 100)
	require.NoError(t, err)
	assert.Equal(t, 2, purged)

	// Purged rows are gone (fail-closed lookups return ErrNotFound).
	for _, gone := range []*store.AgentCredential{expiredPastCutoff, revokedPastCutoff} {
		_, err = s.GetAgentCredentialByJTIHash(ctx, gone.TokenJTIHash)
		assert.ErrorIs(t, err, store.ErrNotFound, "expected %s to be purged", gone.TokenJTIHash)
		_, err = s.GetAgentCredentialByID(ctx, gone.ID)
		assert.ErrorIs(t, err, store.ErrNotFound, "expected %s to be purged by ID", gone.TokenJTIHash)
	}

	// All preserved rows still exist.
	for _, kept := range []*store.AgentCredential{
		atExactCutoff,
		expiredWithinGrace,
		revokedWithinGrace,
		revokedUnexpired,
		activeOldIssued,
	} {
		got, gErr := s.GetAgentCredentialByJTIHash(ctx, kept.TokenJTIHash)
		require.NoError(t, gErr, "expected %s to be preserved", kept.TokenJTIHash)
		assert.Equal(t, kept.ID, got.ID)
	}

	// HasAgentCredentialForRun still sees both within-grace and active runs.
	hasGraceRun, err := s.HasAgentCredentialForRun(ctx, agentID, "run-within-grace")
	require.NoError(t, err)
	assert.True(t, hasGraceRun)

	hasActiveRun, err := s.HasAgentCredentialForRun(ctx, agentID, "run-active-old")
	require.NoError(t, err)
	assert.True(t, hasActiveRun)
}

func TestAgentCredentialStore_PurgeExpiredAgentCredentials_BoundedBatching(t *testing.T) {
	s := NewAgentCredentialStore(enttest.NewClient(t))
	ctx := context.Background()

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-24 * time.Hour)
	projectID := uuid.NewString()
	agentID := uuid.NewString()

	for i := 0; i < 7; i++ {
		require.NoError(t, s.CreateAgentCredential(ctx, &store.AgentCredential{
			AgentID:      agentID,
			ProjectID:    projectID,
			TokenJTIHash: fmt.Sprintf("jti-expired-%d", i),
			IssuedAt:     now.Add(-48 * time.Hour),
			ExpiresAt:    cutoff.Add(-time.Duration(i+1) * time.Minute),
		}))
	}
	for i := 0; i < 2; i++ {
		require.NoError(t, s.CreateAgentCredential(ctx, &store.AgentCredential{
			AgentID:      agentID,
			ProjectID:    projectID,
			TokenJTIHash: fmt.Sprintf("jti-active-%d", i),
			IssuedAt:     now,
			ExpiresAt:    now.Add(10 * time.Hour),
		}))
	}

	n, err := s.PurgeExpiredAgentCredentials(ctx, cutoff, 3)
	require.NoError(t, err)
	assert.Equal(t, 3, n)

	n, err = s.PurgeExpiredAgentCredentials(ctx, cutoff, 3)
	require.NoError(t, err)
	assert.Equal(t, 3, n)

	n, err = s.PurgeExpiredAgentCredentials(ctx, cutoff, 3)
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	n, err = s.PurgeExpiredAgentCredentials(ctx, cutoff, 3)
	require.NoError(t, err)
	assert.Equal(t, 0, n)

	for i := 0; i < 2; i++ {
		_, err = s.GetAgentCredentialByJTIHash(ctx, fmt.Sprintf("jti-active-%d", i))
		require.NoError(t, err)
	}
}

func TestAgentCredentialStore_PurgeExpiredAgentCredentials_NonPositiveLimitDefaults(t *testing.T) {
	s := NewAgentCredentialStore(enttest.NewClient(t))
	ctx := context.Background()

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-24 * time.Hour)
	projectID := uuid.NewString()
	agentID := uuid.NewString()

	for i := 0; i < 2; i++ {
		require.NoError(t, s.CreateAgentCredential(ctx, &store.AgentCredential{
			AgentID:      agentID,
			ProjectID:    projectID,
			TokenJTIHash: fmt.Sprintf("jti-default-expired-%d", i),
			IssuedAt:     now.Add(-48 * time.Hour),
			ExpiresAt:    cutoff.Add(-time.Hour),
		}))
	}
	require.NoError(t, s.CreateAgentCredential(ctx, &store.AgentCredential{
		AgentID:      agentID,
		ProjectID:    projectID,
		TokenJTIHash: "jti-default-active",
		IssuedAt:     now,
		ExpiresAt:    now.Add(time.Hour),
	}))

	n, err := s.PurgeExpiredAgentCredentials(ctx, cutoff, 0)
	require.NoError(t, err)
	assert.Equal(t, 2, n)

	_, err = s.GetAgentCredentialByJTIHash(ctx, "jti-default-active")
	require.NoError(t, err)
}
