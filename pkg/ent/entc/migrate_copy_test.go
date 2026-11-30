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

package entc_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/agentsessionmetrics"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/uploadsession"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/user"
)

func entityTableByName(t *testing.T, table string) ent.EntityTable {
	t.Helper()
	for _, et := range ent.EntityTables {
		if et.Table == table {
			return et
		}
	}
	t.Fatalf("entity table %q not found in ent.EntityTables", table)
	return ent.EntityTable{}
}

func openPairSQLite(t *testing.T) (*ent.Client, *ent.Client) {
	t.Helper()
	ctx := context.Background()
	src, err := entc.OpenSQLite(":memory:", entc.PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	t.Cleanup(func() { _ = src.Close() })
	require.NoError(t, entc.AutoMigrate(ctx, src))

	dst, err := entc.OpenSQLite(":memory:", entc.PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	t.Cleanup(func() { _ = dst.Close() })
	require.NoError(t, entc.AutoMigrate(ctx, dst))
	return src, dst
}

func copyInTx(t *testing.T, ctx context.Context, src, dst *ent.Client, table string, maxRows int) entc.CopyStats {
	t.Helper()
	et := entityTableByName(t, table)
	srcDrv, ok := entc.SQLDriver(src.Driver())
	require.True(t, ok)
	dstDrv, ok := entc.SQLDriver(dst.Driver())
	require.True(t, ok)

	srcTx, err := srcDrv.DB().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = srcTx.Rollback() }()

	dstTx, err := dstDrv.DB().BeginTx(ctx, nil)
	require.NoError(t, err)
	stats, err := entc.CopyEntityTable(ctx, entc.ClientOnTx(srcTx, dialect.SQLite), entc.ClientOnTx(dstTx, dialect.SQLite), et, maxRows)
	if err != nil {
		_ = dstTx.Rollback()
		t.Fatalf("CopyEntityTable(%s): %v", table, err)
	}
	require.NoError(t, dstTx.Commit())
	return stats
}

func TestClientOnTx_CopyEntityTable_CommitAndRollback(t *testing.T) {
	ctx := context.Background()
	src, dst := openPairSQLite(t)

	now := time.Now().UTC().Truncate(time.Second)
	uID := uuid.New()
	require.NoError(t, src.User.Create().
		SetID(uID).
		SetEmail("alice@example.com").
		SetDisplayName("Alice").
		SetRole(user.RoleAdmin).
		SetStatus(user.StatusActive).
		SetCreated(now).
		Exec(ctx))

	usersTable := entityTableByName(t, "users")
	srcDrv, ok := entc.SQLDriver(src.Driver())
	require.True(t, ok)
	dstDrv, ok := entc.SQLDriver(dst.Driver())
	require.True(t, ok)

	// Rollback path: copy inside a tx and roll it back; dst must remain empty.
	srcTx, err := srcDrv.DB().BeginTx(ctx, nil)
	require.NoError(t, err)
	dstTx, err := dstDrv.DB().BeginTx(ctx, nil)
	require.NoError(t, err)

	stats, err := entc.CopyEntityTable(ctx, entc.ClientOnTx(srcTx, dialect.SQLite), entc.ClientOnTx(dstTx, dialect.SQLite), usersTable, 0)
	if err != nil {
		_ = dstTx.Rollback()
		_ = srcTx.Rollback()
		t.Fatalf("CopyEntityTable (rollback case): %v", err)
	}
	require.Equal(t, entc.CopyStats{Source: 1, Filtered: 0, Inserted: 1}, stats)
	require.NoError(t, dstTx.Rollback())
	_ = srcTx.Rollback()

	n, err := dst.User.Query().Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 0, n)

	// Commit path: copy inside a tx and commit; dst must hold the user.
	stats = copyInTx(t, ctx, src, dst, "users", 0)
	require.Equal(t, entc.CopyStats{Source: 1, Filtered: 0, Inserted: 1}, stats)

	got, err := dst.User.Get(ctx, uID)
	require.NoError(t, err)
	require.Equal(t, "alice@example.com", got.Email)
	require.Equal(t, user.RoleAdmin, got.Role)
}

// TestCopyEntityTable_KeysetPagingAllPKTypes exercises multi-page keyset
// pagination across all four Ent primary key types: uuid.UUID (users),
// string (hub_instances), int (conduit_principal_epochs &
// lifecycle_hook_agent_phases), and int64 with custom storage key "seq"
// (agent_lifecycle_outbox), plus an empty table.
func TestCopyEntityTable_KeysetPagingAllPKTypes(t *testing.T) {
	ctx := context.Background()
	src, dst := openPairSQLite(t)
	now := time.Now().UTC().Truncate(time.Second)

	// 1. uuid.UUID PK: 5 rows with page size 2 (non-multiple: pages of 2, 2, 1).
	userIDs := make([]uuid.UUID, 5)
	for i := range userIDs {
		userIDs[i] = uuid.New()
		require.NoError(t, src.User.Create().
			SetID(userIDs[i]).
			SetEmail(fmt.Sprintf("user-%d@example.com", i)).
			SetDisplayName(fmt.Sprintf("User %d", i)).
			SetRole(user.RoleMember).
			SetStatus(user.StatusActive).
			SetCreated(now).
			Exec(ctx))
	}
	uStats := copyInTx(t, ctx, src, dst, "users", 2)
	require.Equal(t, entc.CopyStats{Source: 5, Inserted: 5}, uStats)
	for _, id := range userIDs {
		_, err := dst.User.Get(ctx, id)
		require.NoError(t, err)
	}

	// 2. string PK: 4 rows with page size 2 (exact multiple: pages of 2, 2, 0).
	for i := 0; i < 4; i++ {
		require.NoError(t, src.HubInstance.Create().
			SetID(fmt.Sprintf("hub-inst-%02d", i)).
			SetLabel(fmt.Sprintf("label-%d", i)).
			SetVersion("v1.0.0").
			SetStartedAt(now).
			SetLastSeen(now).
			Exec(ctx))
	}
	hStats := copyInTx(t, ctx, src, dst, "hub_instances", 2)
	require.Equal(t, entc.CopyStats{Source: 4, Inserted: 4}, hStats)
	for i := 0; i < 4; i++ {
		got, err := dst.HubInstance.Get(ctx, fmt.Sprintf("hub-inst-%02d", i))
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf("label-%d", i), got.Label)
	}

	// 3. int PK (explicit SetID added in Phase 2): ConduitPrincipalEpoch & LifecycleHookAgentPhase.
	for i := 1; i <= 5; i++ {
		require.NoError(t, src.ConduitPrincipalEpoch.Create().
			SetID(i*10).
			SetPrincipalKind("agent").
			SetPrincipalID(fmt.Sprintf("agent-%d", i)).
			SetEpoch(int64(i)).
			Exec(ctx))
	}
	cpeStats := copyInTx(t, ctx, src, dst, "conduit_principal_epochs", 2)
	require.Equal(t, entc.CopyStats{Source: 5, Inserted: 5}, cpeStats)
	for i := 1; i <= 5; i++ {
		got, err := dst.ConduitPrincipalEpoch.Get(ctx, i*10)
		require.NoError(t, err)
		require.Equal(t, int64(i), got.Epoch)
	}

	for i := 1; i <= 3; i++ {
		require.NoError(t, src.LifecycleHookAgentPhase.Create().
			SetID(i*100).
			SetAgentID(fmt.Sprintf("agent-%d", i)).
			SetLastPhase("running").
			SetUpdatedAt(now).
			Exec(ctx))
	}
	lhpStats := copyInTx(t, ctx, src, dst, "lifecycle_hook_agent_phases", 2)
	require.Equal(t, entc.CopyStats{Source: 3, Inserted: 3}, lhpStats)
	for i := 1; i <= 3; i++ {
		got, err := dst.LifecycleHookAgentPhase.Get(ctx, i*100)
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf("agent-%d", i), got.AgentID)
	}

	// 4. int64 PK with custom storage key "seq": AgentLifecycleOutbox.
	agentID := uuid.New()
	for i := int64(1); i <= 5; i++ {
		require.NoError(t, src.AgentLifecycleOutbox.Create().
			SetID(i*7).
			SetEventID(uuid.NewString()).
			SetAgentID(agentID).
			SetTransitionRevision(i).
			SetPayload(fmt.Sprintf(`{"seq":%d}`, i)).
			SetCreatedAt(now).
			SetNextAttemptAt(now).
			Exec(ctx))
	}
	outboxStats := copyInTx(t, ctx, src, dst, "agent_lifecycle_outbox", 2)
	require.Equal(t, entc.CopyStats{Source: 5, Inserted: 5}, outboxStats)
	for i := int64(1); i <= 5; i++ {
		got, err := dst.AgentLifecycleOutbox.Get(ctx, i*7)
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf(`{"seq":%d}`, i), got.Payload)
	}

	// 5. Empty table: 0 rows.
	emptyStats := copyInTx(t, ctx, src, dst, "projects", 2)
	require.Equal(t, entc.CopyStats{Source: 0, Filtered: 0, Inserted: 0}, emptyStats)
}

func createSessionMetrics(t *testing.T, c *ent.Client, id uuid.UUID, agentID, sessionID string, startedAt, createdAt time.Time, turns int) {
	t.Helper()
	_, err := c.AgentSessionMetrics.Create().
		SetID(id).
		SetAgentID(agentID).
		SetProjectID("project-1").
		SetSessionID(sessionID).
		SetStartedAt(startedAt).
		SetCreatedAt(createdAt).
		SetTurnCount(turns).
		SetToolCalls(map[string]any{"bash": float64(turns)}).
		Save(context.Background())
	require.NoError(t, err)
}

// TestCopyEntityTable_SessionMetricsCollisionsKeepEarliest verifies the
// NeedsAll whole-table RowFilter path for AgentSessionMetrics: colliding rows
// on (agent_id, session_id, started_at) keep the earliest stored row (by
// created_at, then id) and report the rest as Filtered.
func TestCopyEntityTable_SessionMetricsCollisionsKeepEarliest(t *testing.T) {
	ctx := context.Background()
	src, dst := openPairSQLite(t)

	// Recreate a source from before the unique index existed.
	drv, ok := entc.SQLDriver(src.Driver())
	require.True(t, ok)
	_, err := drv.DB().ExecContext(ctx, "DROP INDEX agentsessionmetrics_agent_id_session_id_started_at")
	require.NoError(t, err)

	start := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	created := start.Add(time.Hour)
	resent := uuid.New()
	retried := uuid.New()
	first := uuid.New()
	createSessionMetrics(t, src, resent, "agent-a", "s1", start, created.Add(2*time.Minute), 30)
	createSessionMetrics(t, src, retried, "agent-a", "s1", start, created.Add(time.Minute), 20)
	createSessionMetrics(t, src, first, "agent-a", "s1", start, created, 10)

	tieLow := uuid.MustParse("00000000-0000-0000-0000-00000000000a")
	tieHigh := uuid.MustParse("00000000-0000-0000-0000-00000000000b")
	createSessionMetrics(t, src, tieHigh, "agent-a", "s2", start, created, 2)
	createSessionMetrics(t, src, tieLow, "agent-a", "s2", start, created, 1)

	segment2 := uuid.New()
	createSessionMetrics(t, src, segment2, "agent-a", "s1", start.Add(time.Hour), created.Add(time.Hour), 5)

	stats := copyInTx(t, ctx, src, dst, "agent_session_metrics", 2)
	require.Equal(t, entc.CopyStats{Source: 6, Filtered: 3, Inserted: 3}, stats)

	rows, err := dst.AgentSessionMetrics.Query().Order(agentsessionmetrics.ByCreatedAt()).All(ctx)
	require.NoError(t, err)
	got := map[uuid.UUID]int{}
	for _, r := range rows {
		got[r.ID] = r.TurnCount
	}
	require.Equal(t, map[uuid.UUID]int{first: 10, tieLow: 1, segment2: 5}, got)
}

// TestCopyEntityTable_UploadSessionHeadBytesAndNull verifies that
// UploadSession.Head (*[]byte, Optional().Nillable() with only SetHead([]byte))
// copies byte-for-byte when non-nil and remains SQL NULL when unset.
func TestCopyEntityTable_UploadSessionHeadBytesAndNull(t *testing.T) {
	ctx := context.Background()
	src, dst := openPairSQLite(t)
	now := time.Now().UTC().Truncate(time.Second)

	wantBytes := []byte("HEADBYTES\x00\xff")
	require.NoError(t, src.UploadSession.Create().
		SetID("sess-with-head").
		SetHubID("hub-1").
		SetOwnerKind("user").
		SetOwnerID("user-1").
		SetTargetKind(uploadsession.TargetKindChatAttachment).
		SetFileName("a.bin").
		SetDeclaredSize(128).
		SetHead(wantBytes).
		SetStagingRef("staging/a").
		SetIdleExpiresAt(now.Add(time.Hour)).
		SetHardExpiresAt(now.Add(2*time.Hour)).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Exec(ctx))

	require.NoError(t, src.UploadSession.Create().
		SetID("sess-nil-head").
		SetHubID("hub-1").
		SetOwnerKind("user").
		SetOwnerID("user-1").
		SetTargetKind(uploadsession.TargetKindChatAttachment).
		SetFileName("b.bin").
		SetDeclaredSize(64).
		SetStagingRef("staging/b").
		SetIdleExpiresAt(now.Add(time.Hour)).
		SetHardExpiresAt(now.Add(2*time.Hour)).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Exec(ctx))

	stats := copyInTx(t, ctx, src, dst, "upload_sessions", 10)
	require.Equal(t, entc.CopyStats{Source: 2, Inserted: 2}, stats)

	gotWithHead, err := dst.UploadSession.Get(ctx, "sess-with-head")
	require.NoError(t, err)
	require.NotNil(t, gotWithHead.Head)
	require.Equal(t, wantBytes, *gotWithHead.Head)

	// Confirm the NULL row is stored as SQL NULL (not an empty BLOB).
	dstDrv, ok := entc.SQLDriver(dst.Driver())
	require.True(t, ok)
	var headIsNull bool
	err = dstDrv.DB().QueryRowContext(ctx, `SELECT head IS NULL FROM upload_sessions WHERE id = ?`, "sess-nil-head").Scan(&headIsNull)
	require.NoError(t, err)
	require.True(t, headIsNull, "expected upload_sessions.head to remain SQL NULL when source was NULL")
}
