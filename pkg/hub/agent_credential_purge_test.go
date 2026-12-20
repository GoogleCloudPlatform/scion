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

package hub

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type credPurgeLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *credPurgeLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *credPurgeLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureCredPurgeSlogForTest(t *testing.T) *credPurgeLogBuffer {
	t.Helper()
	buf := &credPurgeLogBuffer{}
	origSlog := slog.Default()
	origLogWriter := log.Writer()
	origLogFlags := log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() {
		slog.SetDefault(origSlog)
		log.SetOutput(origLogWriter)
		log.SetFlags(origLogFlags)
	})
	return buf
}

type failingPurgeAgentCredentialStore struct {
	store.AgentCredentialStore
	err error
}

func (f *failingPurgeAgentCredentialStore) PurgeExpiredAgentCredentials(_ context.Context, _ time.Time, _ int) (int, error) {
	return 0, f.err
}

func TestAgentCredentialPurgeHandler_GraceWindowLoggingAndPreservation(t *testing.T) {
	credStore := newMemAgentCredentialStore()
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	expiredPastGraceJTI := "expired-past-grace-jti"
	expiredPastGraceHash := hashJTI(expiredPastGraceJTI)
	expiredPastGrace := &store.AgentCredential{
		ID:           "cred-expired-past-grace",
		AgentID:      "agent-1",
		ProjectID:    "project-1",
		TokenJTIHash: expiredPastGraceHash,
		RunID:        "run-old",
		IssuedAt:     now.Add(-48 * time.Hour),
		ExpiresAt:    now.Add(-25 * time.Hour),
	}
	require.NoError(t, credStore.CreateAgentCredential(ctx, expiredPastGrace))

	expiredWithinGrace := &store.AgentCredential{
		ID:           "cred-expired-within-grace",
		AgentID:      "agent-1",
		ProjectID:    "project-1",
		TokenJTIHash: hashJTI("expired-within-grace-jti"),
		RunID:        "run-grace",
		IssuedAt:     now.Add(-20 * time.Hour),
		ExpiresAt:    now.Add(-12 * time.Hour),
	}
	require.NoError(t, credStore.CreateAgentCredential(ctx, expiredWithinGrace))

	revokedUnexpired := &store.AgentCredential{
		ID:           "cred-revoked-unexpired",
		AgentID:      "agent-1",
		ProjectID:    "project-1",
		TokenJTIHash: hashJTI("revoked-unexpired-jti"),
		RunID:        "run-revoked",
		IssuedAt:     now.Add(-time.Hour),
		ExpiresAt:    now.Add(9 * time.Hour),
	}
	require.NoError(t, credStore.CreateAgentCredential(ctx, revokedUnexpired))
	require.NoError(t, credStore.RevokeAgentCredential(ctx, revokedUnexpired.ID, "system", "agent_deleted"))

	active := &store.AgentCredential{
		ID:           "cred-active",
		AgentID:      "agent-1",
		ProjectID:    "project-1",
		TokenJTIHash: hashJTI("active-jti"),
		RunID:        "run-active",
		IssuedAt:     now,
		ExpiresAt:    now.Add(10 * time.Hour),
	}
	require.NoError(t, credStore.CreateAgentCredential(ctx, active))

	logBuf := captureCredPurgeSlogForTest(t)

	handler := newAgentCredentialPurgeHandler(credStore, func() time.Time { return now })
	handler(ctx)

	// Expired row past 24h grace is purged and fails closed on status evaluation.
	_, err := evaluateAgentCredentialStatus(ctx, credStore, expiredPastGraceJTI, "agent-1")
	assert.ErrorIs(t, err, errAgentCredentialNotFound)

	// Within-grace, revoked-unexpired, and active rows are preserved.
	for _, kept := range []*store.AgentCredential{expiredWithinGrace, revokedUnexpired, active} {
		got, gErr := credStore.GetAgentCredentialByJTIHash(ctx, kept.TokenJTIHash)
		require.NoError(t, gErr, "expected %s to remain", kept.ID)
		assert.Equal(t, kept.ID, got.ID)
	}
	hasGraceRun, err := credStore.HasAgentCredentialForRun(ctx, "agent-1", "run-grace")
	require.NoError(t, err)
	assert.True(t, hasGraceRun)

	// Structured INFO log reports count and cutoff, without JTI hashes or credential IDs.
	logged := logBuf.String()
	assert.Contains(t, logged, "Scheduler: purged expired agent credentials")
	assert.Contains(t, logged, "count=1")
	assert.Contains(t, logged, "cutoff=2026-12-19T12:00:00")
	assert.NotContains(t, logged, expiredPastGraceHash)
	assert.NotContains(t, logged, expiredPastGrace.ID)
}

func TestAgentCredentialPurgeHandler_ZeroPurgedDoesNotLogInfo(t *testing.T) {
	credStore := newMemAgentCredentialStore()
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	require.NoError(t, credStore.CreateAgentCredential(ctx, &store.AgentCredential{
		ID:           "cred-active",
		AgentID:      "agent-1",
		ProjectID:    "project-1",
		TokenJTIHash: hashJTI("active-only-jti"),
		IssuedAt:     now,
		ExpiresAt:    now.Add(time.Hour),
	}))

	logBuf := captureCredPurgeSlogForTest(t)

	handler := newAgentCredentialPurgeHandler(credStore, func() time.Time { return now })
	handler(ctx)

	assert.NotContains(t, logBuf.String(), "Scheduler: purged expired agent credentials")
}

func TestAgentCredentialPurgeHandler_BoundedBatchesAndPerTickBudget(t *testing.T) {
	credStore := newMemAgentCredentialStore()
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	for i := 0; i < 7; i++ {
		require.NoError(t, credStore.CreateAgentCredential(ctx, &store.AgentCredential{
			ID:           fmt.Sprintf("cred-exp-%d", i),
			AgentID:      "agent-1",
			ProjectID:    "project-1",
			TokenJTIHash: hashJTI(fmt.Sprintf("exp-jti-%d", i)),
			IssuedAt:     now.Add(-48 * time.Hour),
			ExpiresAt:    now.Add(-25 * time.Hour),
		}))
	}
	require.NoError(t, credStore.CreateAgentCredential(ctx, &store.AgentCredential{
		ID:           "cred-keep",
		AgentID:      "agent-1",
		ProjectID:    "project-1",
		TokenJTIHash: hashJTI("keep-jti"),
		IssuedAt:     now,
		ExpiresAt:    now.Add(10 * time.Hour),
	}))

	// 2 rows per batch * 2 batches per tick = at most 4 rows purged per tick.
	handler := newAgentCredentialPurgeHandlerWithLimits(
		credStore,
		func() time.Time { return now },
		24*time.Hour,
		2,
		2,
		5*time.Second,
	)

	// Tick 1: drains 4 of 7 expired rows, leaving 3 expired + 1 active = 4.
	handler(ctx)
	credStore.mu.Lock()
	remainingAfterTick1 := len(credStore.byID)
	credStore.mu.Unlock()
	assert.Equal(t, 4, remainingAfterTick1)

	// Tick 2: drains remaining 3 expired rows, leaving only the 1 active row.
	handler(ctx)
	credStore.mu.Lock()
	remainingAfterTick2 := len(credStore.byID)
	credStore.mu.Unlock()
	assert.Equal(t, 1, remainingAfterTick2)

	_, err := credStore.GetAgentCredentialByJTIHash(ctx, hashJTI("keep-jti"))
	require.NoError(t, err)
}

func TestAgentCredentialPurgeHandler_StoreErrorAndNilStore(t *testing.T) {
	// Nil store must not panic.
	newAgentCredentialPurgeHandler(nil, time.Now)(context.Background())

	logBuf := captureCredPurgeSlogForTest(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	failingStore := &failingPurgeAgentCredentialStore{err: errors.New("db unavailable")}

	newAgentCredentialPurgeHandler(failingStore, func() time.Time { return now })(context.Background())

	logged := logBuf.String()
	assert.Contains(t, logged, "Scheduler: agent credential purge failed")
	assert.Contains(t, logged, "db unavailable")
}
