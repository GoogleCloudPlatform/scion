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
	"database/sql"
	"errors"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceplaybackattempt"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceproactiverateevent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// PostgreSQL lock-wait regression tests for ptone/scion#12731.
//
// Always compiled; Postgres lock-wait tests skip unless built with
// -tags integration and SCION_TEST_POSTGRES_URL is set (same gate as
// decision_race_postgres_test.go):
//
//	SCION_TEST_POSTGRES_URL='postgres://postgres:postgres@127.0.0.1:5432/postgres?sslmode=disable' \
//	  go test -buildvcs=false -tags integration -race -v \
//	    -run 'TestVoiceProactiveStore_CatchupRecap_.*LockWait.*_Postgres' \
//	    ./pkg/store/entadapter/

// TestVoiceProactiveClockNowMsQueries_UseClockTimestampOnPostgres verifies
// without a live Postgres instance that post-lock clock queries on the Postgres
// dialect use clock_timestamp() (live wall clock) rather than NOW() (frozen at
// BEGIN).
func TestVoiceProactiveClockNowMsQueries_UseClockTimestampOnPostgres(t *testing.T) {
	pgClient := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, nil)))
	ps := NewVoiceProactiveStore(pgClient)
	cs := NewVoiceContinuityStore(pgClient)

	require.Contains(t, ps.dbNowMsQuery(), "clock_timestamp()")
	require.NotContains(t, ps.dbNowMsQuery(), "NOW()")
	require.Contains(t, cs.dbClockNowMsQuery(), "clock_timestamp()")
	require.NotContains(t, cs.dbClockNowMsQuery(), "NOW()")

	sqliteClient := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, nil)))
	psSQLite := NewVoiceProactiveStore(sqliteClient)
	csSQLite := NewVoiceContinuityStore(sqliteClient)

	require.Contains(t, psSQLite.dbNowMsQuery(), "julianday('now')")
	require.Contains(t, csSQLite.dbClockNowMsQuery(), "julianday('now')")
}

func pgClockNowMs(t *testing.T, ctx context.Context, db *sql.DB) int64 {
	t.Helper()
	var nowMs int64
	err := db.QueryRowContext(ctx, `SELECT CAST(FLOOR(EXTRACT(EPOCH FROM clock_timestamp()) * 1000) AS BIGINT)`).Scan(&nowMs)
	require.NoError(t, err)
	return nowMs
}

// waitForTableLockWaiter polls pg_locks / pg_stat_activity until another
// backend in the current database is actively blocked waiting for a row lock
// on a query matching queryPattern (e.g. "%voice_playback_leases%" or
// "%voice_proactive_preferences%").
func waitForTableLockWaiter(t *testing.T, ctx context.Context, db *sql.DB, queryPattern string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var blocked int
		err := db.QueryRowContext(ctx, `
SELECT COUNT(*)
FROM pg_locks l
JOIN pg_stat_activity a ON a.pid = l.pid
WHERE NOT l.granted
  AND a.datname = current_database()
  AND a.pid <> pg_backend_pid()
  AND a.wait_event_type = 'Lock'
  AND a.query ILIKE $1
`, queryPattern).Scan(&blocked)
		require.NoError(t, err)
		if blocked > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for Tx B to block on lock matching %q", timeout, queryPattern)
}

func waitUntilPGClockPast(t *testing.T, ctx context.Context, db *sql.DB, targetMs int64) {
	t.Helper()
	for pgClockNowMs(t, ctx, db) <= targetMs {
		time.Sleep(15 * time.Millisecond)
	}
}

func setPGLeaseExpiryOffsetMs(t *testing.T, ctx context.Context, db *sql.DB, ownerUID uuid.UUID, offsetMs int64) int64 {
	t.Helper()
	var expMs int64
	err := db.QueryRowContext(ctx, `
UPDATE voice_playback_leases
SET expires_at_ms = CAST(FLOOR(EXTRACT(EPOCH FROM clock_timestamp()) * 1000) AS BIGINT) + $2,
    expires_at    = clock_timestamp() + ($2 * interval '1 millisecond')
WHERE owner_user_id = $1
RETURNING expires_at_ms`, ownerUID, offsetMs).Scan(&expMs)
	require.NoError(t, err)
	return expMs
}

// TestVoiceProactiveStore_CatchupRecap_SettleLeaseExpiryDuringLockWait_Postgres
// verifies that if Tx B (SettleCatchupRecap with completed=true) begins its
// PostgreSQL transaction BEFORE lease expiry, blocks on Tx A's FOR UPDATE lock
// on voice_playback_leases across the expiry instant, and acquires the lock
// AFTER expiry, Tx B observes post-lock wall-clock time (clock_timestamp) and
// rejects completion credit (0 rows settled), while expired same-generation
// interruption teardown (completed=false) remains allowed.
func TestVoiceProactiveStore_CatchupRecap_SettleLeaseExpiryDuringLockWait_Postgres(t *testing.T) {
	requirePostgres(t)

	ctx := context.Background()
	client := newTestEntClient(t)
	ps := NewVoiceProactiveStore(client)
	cs := NewVoiceContinuityStore(client)

	drv, ok := entc.SQLDriver(client.Driver())
	require.True(t, ok)
	db := drv.DB()

	ownerID := uuid.NewString()
	ownerUID := uuid.MustParse(ownerID)
	projID, agentID := uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	gen1 := acquireTestLease(t, cs, ownerID, "vd_tab_a", true)
	u1 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(-20*time.Second), "Item 1.")
	u2 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(-10*time.Second), "Item 2.")

	claim1, err := ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
		OwnerUserID:     ownerID,
		DeviceID:        "vd_tab_a",
		LeaseGeneration: gen1,
		ConnectCutoffAt: now,
		Items:           recapKeysFor(u1, u2),
	})
	require.NoError(t, err)

	expMs := setPGLeaseExpiryOffsetMs(t, ctx, db, ownerUID, 600)

	// Tx A starts before expiry and holds the FOR UPDATE lock on the lease row
	// without modifying it, exercising both pre-lock clock reads and LockRows.
	txA, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = txA.Rollback() }()

	var lockedOwner uuid.UUID
	err = txA.QueryRowContext(ctx, `SELECT owner_user_id FROM voice_playback_leases WHERE owner_user_id = $1 FOR UPDATE`, ownerUID).Scan(&lockedOwner)
	require.NoError(t, err)

	type settleResult struct {
		n   int64
		err error
	}
	doneB := make(chan settleResult, 1)
	go func() {
		n, sErr := ps.SettleCatchupRecap(ctx, ownerID, claim1.ClaimID, claim1.AttemptID, gen1, true, "completed", time.Time{})
		doneB <- settleResult{n: n, err: sErr}
	}()

	// Confirm Tx B entered its transaction and is blocked on Tx A's lease row
	// lock strictly BEFORE the lease expires.
	waitForTableLockWaiter(t, ctx, db, "%voice_playback_leases%", 2*time.Second)
	require.Less(t, pgClockNowMs(t, ctx, db), expMs, "Tx B must enter lease lock wait before expiry")

	// Hold Tx A's lock across the expiry boundary, then commit.
	waitUntilPGClockPast(t, ctx, db, expMs+50)
	require.NoError(t, txA.Commit())

	res := <-doneB
	require.NoError(t, res.err)
	require.Equal(t, int64(0), res.n, "lease expired during lease lock wait: SettleCatchupRecap must reject completion credit")

	att, err := client.VoicePlaybackAttempt.Get(ctx, uuid.MustParse(claim1.AttemptID))
	require.NoError(t, err)
	require.Equal(t, voiceplaybackattempt.StateStarted, att.State)
	for _, id := range []string{u1.ID, u2.ID} {
		got, err := ps.GetUpdate(ctx, ownerID, id)
		require.NoError(t, err)
		require.Equal(t, store.VoiceProactiveRecapClaimed, got.RecapState)
		require.Empty(t, got.RecapOutcome)
		require.Nil(t, got.RecapSettledAt)
	}

	// Expired same-generation interruption teardown must still succeed.
	interrupted, err := ps.SettleCatchupRecap(ctx, ownerID, claim1.ClaimID, claim1.AttemptID, gen1, false, store.VoiceProactiveRecapInterrupted, time.Time{})
	require.NoError(t, err)
	require.Equal(t, int64(2), interrupted)
	att, err = client.VoicePlaybackAttempt.Get(ctx, uuid.MustParse(claim1.AttemptID))
	require.NoError(t, err)
	require.Equal(t, voiceplaybackattempt.StateInterrupted, att.State)
}

// TestVoiceProactiveStore_CatchupRecap_ClaimLeaseExpiryDuringLockWait_Postgres
// verifies that when Tx B (ClaimCatchupRecap) starts before lease expiry and
// blocks on Tx A's FOR UPDATE lock on voice_playback_leases until after expiry,
// ClaimCatchupRecap fails with store.ErrVoicePlaybackLeaseLost and consumes 0
// proactive rate slots.
func TestVoiceProactiveStore_CatchupRecap_ClaimLeaseExpiryDuringLockWait_Postgres(t *testing.T) {
	requirePostgres(t)

	ctx := context.Background()
	client := newTestEntClient(t)
	ps := NewVoiceProactiveStore(client)
	cs := NewVoiceContinuityStore(client)

	drv, ok := entc.SQLDriver(client.Driver())
	require.True(t, ok)
	db := drv.DB()

	ownerID := uuid.NewString()
	ownerUID := uuid.MustParse(ownerID)
	projID, agentID := uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	gen1 := acquireTestLease(t, cs, ownerID, "vd_tab_a", true)
	u1 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(-20*time.Second), "Item 1.")
	u2 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(-10*time.Second), "Item 2.")

	expMs := setPGLeaseExpiryOffsetMs(t, ctx, db, ownerUID, 600)

	txA, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = txA.Rollback() }()

	var lockedOwner uuid.UUID
	err = txA.QueryRowContext(ctx, `SELECT owner_user_id FROM voice_playback_leases WHERE owner_user_id = $1 FOR UPDATE`, ownerUID).Scan(&lockedOwner)
	require.NoError(t, err)

	type claimResult struct {
		res *store.VoiceProactiveRecapClaimResult
		err error
	}
	doneB := make(chan claimResult, 1)
	go func() {
		res, cErr := ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
			OwnerUserID:     ownerID,
			DeviceID:        "vd_tab_a",
			LeaseGeneration: gen1,
			ConnectCutoffAt: now,
			Items:           recapKeysFor(u1, u2),
		})
		doneB <- claimResult{res: res, err: cErr}
	}()

	waitForTableLockWaiter(t, ctx, db, "%voice_playback_leases%", 2*time.Second)
	require.Less(t, pgClockNowMs(t, ctx, db), expMs, "Tx B must enter lease lock wait before expiry")

	waitUntilPGClockPast(t, ctx, db, expMs+50)
	require.NoError(t, txA.Commit())

	got := <-doneB
	require.True(t, errors.Is(got.err, store.ErrVoicePlaybackLeaseLost), "expected ErrVoicePlaybackLeaseLost after lease lock-wait expiry, got res=%+v err=%v", got.res, got.err)

	for _, id := range []string{u1.ID, u2.ID} {
		u, err := ps.GetUpdate(ctx, ownerID, id)
		require.NoError(t, err)
		require.Equal(t, store.VoiceProactiveRecapNone, u.RecapState)
	}
	rateCount, err := client.VoiceProactiveRateEvent.Query().
		Where(voiceproactiverateevent.OwnerUserIDEQ(ownerUID)).
		Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 0, rateCount)
}

// TestVoiceProactiveStore_CatchupRecap_SettlePrefsLockWaitLeaseExpiry_Postgres
// verifies that if Tx B (SettleCatchupRecap with completed=true) acquires the
// voice_playback_leases FOR UPDATE lock BEFORE lease expiry, then blocks on
// Tx A's FOR UPDATE lock on voice_proactive_preferences across the expiry
// instant, Tx B rechecks expiry against fresh clock_timestamp() AFTER holding
// both locks and rejects completion credit, while preserving expired
// same-generation interruption teardown.
func TestVoiceProactiveStore_CatchupRecap_SettlePrefsLockWaitLeaseExpiry_Postgres(t *testing.T) {
	requirePostgres(t)

	ctx := context.Background()
	client := newTestEntClient(t)
	ps := NewVoiceProactiveStore(client)
	cs := NewVoiceContinuityStore(client)

	drv, ok := entc.SQLDriver(client.Driver())
	require.True(t, ok)
	db := drv.DB()

	ownerID := uuid.NewString()
	ownerUID := uuid.MustParse(ownerID)
	projID, agentID := uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	gen1 := acquireTestLease(t, cs, ownerID, "vd_tab_a", true)
	u1 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(-20*time.Second), "Item 1.")
	u2 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(-10*time.Second), "Item 2.")

	claim1, err := ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
		OwnerUserID:     ownerID,
		DeviceID:        "vd_tab_a",
		LeaseGeneration: gen1,
		ConnectCutoffAt: now,
		Items:           recapKeysFor(u1, u2),
	})
	require.NoError(t, err)

	expMs := setPGLeaseExpiryOffsetMs(t, ctx, db, ownerUID, 600)

	// Tx A holds ONLY the owner-preferences row lock (not the lease lock),
	// mirroring AbandonStaleRecapClaims or concurrent preference writes.
	txA, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = txA.Rollback() }()

	var lockedPrefsOwner uuid.UUID
	err = txA.QueryRowContext(ctx, `SELECT owner_user_id FROM voice_proactive_preferences WHERE owner_user_id = $1 FOR UPDATE`, ownerUID).Scan(&lockedPrefsOwner)
	require.NoError(t, err)

	type settleResult struct {
		n   int64
		err error
	}
	doneB := make(chan settleResult, 1)
	go func() {
		n, sErr := ps.SettleCatchupRecap(ctx, ownerID, claim1.ClaimID, claim1.AttemptID, gen1, true, "completed", time.Time{})
		doneB <- settleResult{n: n, err: sErr}
	}()

	// Tx B acquires voice_playback_leases FOR UPDATE before expiry, then blocks
	// on voice_proactive_preferences FOR UPDATE before expiry.
	waitForTableLockWaiter(t, ctx, db, "%voice_proactive_preferences%", 2*time.Second)
	require.Less(t, pgClockNowMs(t, ctx, db), expMs, "Tx B must enter prefs lock wait before expiry")

	waitUntilPGClockPast(t, ctx, db, expMs+50)
	require.NoError(t, txA.Commit())

	res := <-doneB
	require.NoError(t, res.err)
	require.Equal(t, int64(0), res.n, "lease expired during prefs lock wait: SettleCatchupRecap must reject completion credit")

	att, err := client.VoicePlaybackAttempt.Get(ctx, uuid.MustParse(claim1.AttemptID))
	require.NoError(t, err)
	require.Equal(t, voiceplaybackattempt.StateStarted, att.State)
	for _, id := range []string{u1.ID, u2.ID} {
		got, err := ps.GetUpdate(ctx, ownerID, id)
		require.NoError(t, err)
		require.Equal(t, store.VoiceProactiveRecapClaimed, got.RecapState)
		require.Empty(t, got.RecapOutcome)
		require.Nil(t, got.RecapSettledAt)
	}

	// Expired same-generation interruption teardown must still succeed.
	interrupted, err := ps.SettleCatchupRecap(ctx, ownerID, claim1.ClaimID, claim1.AttemptID, gen1, false, store.VoiceProactiveRecapInterrupted, time.Time{})
	require.NoError(t, err)
	require.Equal(t, int64(2), interrupted)
	att, err = client.VoicePlaybackAttempt.Get(ctx, uuid.MustParse(claim1.AttemptID))
	require.NoError(t, err)
	require.Equal(t, voiceplaybackattempt.StateInterrupted, att.State)
}

// TestVoiceProactiveStore_CatchupRecap_ClaimPrefsLockWaitLeaseExpiry_Postgres
// verifies that if Tx B (ClaimCatchupRecap) passes VerifyLeaseInTx BEFORE lease
// expiry and then blocks on Tx A's FOR UPDATE lock on
// voice_proactive_preferences across the expiry instant, Tx B rechecks lease
// ownership and expiry against fresh clock_timestamp() AFTER holding both
// locks, returns store.ErrVoicePlaybackLeaseLost, leaves updates unclaimed,
// and charges 0 proactive rate slots.
func TestVoiceProactiveStore_CatchupRecap_ClaimPrefsLockWaitLeaseExpiry_Postgres(t *testing.T) {
	requirePostgres(t)

	ctx := context.Background()
	client := newTestEntClient(t)
	ps := NewVoiceProactiveStore(client)
	cs := NewVoiceContinuityStore(client)

	drv, ok := entc.SQLDriver(client.Driver())
	require.True(t, ok)
	db := drv.DB()

	ownerID := uuid.NewString()
	ownerUID := uuid.MustParse(ownerID)
	projID, agentID := uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	gen1 := acquireTestLease(t, cs, ownerID, "vd_tab_a", true)
	u1 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(-20*time.Second), "Item 1.")
	u2 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(-10*time.Second), "Item 2.")
	require.NoError(t, ensureOwnerPrefsAnchor(ctx, client, ownerUID, now))

	expMs := setPGLeaseExpiryOffsetMs(t, ctx, db, ownerUID, 600)

	txA, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = txA.Rollback() }()

	var lockedPrefsOwner uuid.UUID
	err = txA.QueryRowContext(ctx, `SELECT owner_user_id FROM voice_proactive_preferences WHERE owner_user_id = $1 FOR UPDATE`, ownerUID).Scan(&lockedPrefsOwner)
	require.NoError(t, err)

	type claimResult struct {
		res *store.VoiceProactiveRecapClaimResult
		err error
	}
	doneB := make(chan claimResult, 1)
	go func() {
		res, cErr := ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
			OwnerUserID:     ownerID,
			DeviceID:        "vd_tab_a",
			LeaseGeneration: gen1,
			ConnectCutoffAt: now,
			Items:           recapKeysFor(u1, u2),
		})
		doneB <- claimResult{res: res, err: cErr}
	}()

	waitForTableLockWaiter(t, ctx, db, "%voice_proactive_preferences%", 2*time.Second)
	require.Less(t, pgClockNowMs(t, ctx, db), expMs, "Tx B must enter prefs lock wait before expiry")

	waitUntilPGClockPast(t, ctx, db, expMs+50)
	require.NoError(t, txA.Commit())

	got := <-doneB
	require.True(t, errors.Is(got.err, store.ErrVoicePlaybackLeaseLost), "expected ErrVoicePlaybackLeaseLost after prefs lock-wait expiry, got res=%+v err=%v", got.res, got.err)

	for _, id := range []string{u1.ID, u2.ID} {
		u, err := ps.GetUpdate(ctx, ownerID, id)
		require.NoError(t, err)
		require.Equal(t, store.VoiceProactiveRecapNone, u.RecapState)
	}
	rateCount, err := client.VoiceProactiveRateEvent.Query().
		Where(voiceproactiverateevent.OwnerUserIDEQ(ownerUID)).
		Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 0, rateCount)
}
