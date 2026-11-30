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

//go:build integration

package servermigrate

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/group"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/hubencryptionpolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/migrate"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/user"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
)

// TestServerMigrate_Phase1_Postgres verifies the Phase 1 vertical slice end to
// end against PostgreSQL 16:
//   - Plan construction from ent.EntityTables + migrate.Tables + Postgres introspection
//   - Default Run refuses to commit partial Phase 1 runs (rolls back, leaves target empty)
//   - Assumptions A1 (all 6 Increment columns have pg_get_serial_sequence),
//     A2 (fresh AutoMigrate + Init leaves all non-ledger tables at 0 rows), and
//     A3 (store-API-written SQLite TEXT timestamps parse cleanly)
//   - Phase 1 allow-list commit across all 4 families:
//     users + groups + hub_encryption_policy (EntCopy),
//     group_child_groups (RawCopy M2M join),
//     webchat_thread (RawCopy with timestamp conversion),
//     artifact -> artifact_version (RawCopy with FK ordering + quoted "key")
//   - Sequence reset on hub_encryption_policy.id (next auto-ID insert gets max+1)
//   - Empty-target refusal on a second run
//   - Mid-copy failure rollback leaves target data tables empty
func TestServerMigrate_Phase1_Postgres(t *testing.T) {
	baseDSN := os.Getenv("SCION_TEST_POSTGRES_URL")
	if baseDSN == "" {
		baseDSN = os.Getenv("SCION_PG_TEST_DSN")
	}
	if baseDSN == "" {
		t.Skip("SCION_TEST_POSTGRES_URL (or SCION_PG_TEST_DSN) not set; skipping Postgres integration test")
	}
	ctx := context.Background()

	// Seed SQLite source with real Ent, webchat, and artifact store APIs.
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "hub.db")
	seed := seedPhase1SQLiteSource(t, ctx, srcPath)

	src, err := entc.OpenSQLiteReadOnly("file:" + srcPath + "?cache=shared")
	if err != nil {
		t.Fatalf("open source sqlite read-only: %v", err)
	}
	defer func() { _ = src.Close() }()

	// Open isolated Postgres schema and run Ent AutoMigrate.
	dstDSN := newIsolatedPostgresSchema(t, baseDSN)
	dst, err := entc.OpenPostgres(dstDSN, entc.PoolConfig{MaxOpenConns: 10, MaxIdleConns: 5})
	if err != nil {
		t.Fatalf("open destination postgres: %v", err)
	}
	defer func() { _ = dst.Close() }()

	if err := entc.AutoMigrate(ctx, dst); err != nil {
		t.Fatalf("auto-migrate destination: %v", err)
	}

	// 1. Initialize non-Ent target schemas and confirm Assumptions A1, A2, and
	// ledger parity on the freshly initialized empty target before Run commits.
	dstDrv, ok := entc.SQLDriver(dst.Driver())
	if !ok {
		t.Fatal("destination driver not sql")
	}
	dstDB := dstDrv.DB()
	if err := artifacts.NewStore(dstDB, "postgres").Init(ctx); err != nil {
		t.Fatalf("init destination artifacts: %v", err)
	}
	if err := hub.NewWebChatStore(dstDB, "postgres").Init(); err != nil {
		t.Fatalf("init destination webchat: %v", err)
	}

	// A1: every Increment: true column in migrate.Tables must be discovered by pg_get_serial_sequence.
	var allEntTableNames []string
	wantSeqs := make(map[string]bool)
	for _, mt := range migrate.Tables {
		allEntTableNames = append(allEntTableNames, mt.Name)
		for _, col := range mt.Columns {
			if col.Increment {
				wantSeqs[mt.Name+"."+col.Name] = true
			}
		}
	}
	discoveredSeqs, err := DiscoverSequences(ctx, dstDB, allEntTableNames)
	if err != nil {
		t.Fatalf("A1 DiscoverSequences: %v", err)
	}
	gotSeqs := make(map[string]bool, len(discoveredSeqs))
	for _, s := range discoveredSeqs {
		gotSeqs[s.Table+"."+s.Column] = true
	}
	for want := range wantSeqs {
		if !gotSeqs[want] {
			t.Errorf("A1 FAILED: Increment column %s not discovered by pg_get_serial_sequence", want)
		}
	}
	t.Logf("A1 confirmed: discovered %d sequences covering all %d Increment columns", len(discoveredSeqs), len(wantSeqs))

	// A2: fresh AutoMigrate + artifacts.Init + webchat.Init leaves all non-ledger tables at 0 rows.
	plan, err := BuildPlan(ctx, dstDB)
	if err != nil {
		t.Fatalf("A2 BuildPlan: %v", err)
	}
	if err := checkTargetEmpty(ctx, dstDB, plan); err != nil {
		t.Fatalf("A2 FAILED: fresh target not empty: %v", err)
	}
	t.Logf("A2 confirmed: all non-ledger tables in %d-table plan have 0 rows after Init", len(plan.Tables))

	// Phase 3 unit guard §6.1 item 7 (Postgres half): fresh SQLite Init() ledger
	// sets must equal fresh Postgres Init() ledger sets.
	srcDrv, ok := entc.SQLDriver(src.Driver())
	if !ok {
		t.Fatal("source driver not sql")
	}
	srcReadTx, err := srcDrv.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin source read tx for ledger parity: %v", err)
	}
	for _, ledger := range []string{"artifact_migrations", "webchat_migrations"} {
		srcSteps, err := readSQLiteLedgerSteps(ctx, srcReadTx, ledger)
		if err != nil {
			_ = srcReadTx.Rollback()
			t.Fatalf("read SQLite %s: %v", ledger, err)
		}
		dstSteps, err := readPostgresLedgerSteps(ctx, dstDB, ledger)
		if err != nil {
			_ = srcReadTx.Rollback()
			t.Fatalf("read Postgres %s: %v", ledger, err)
		}
		canonSrc := canonicalLedgerSteps(ledger, srcSteps)
		if len(canonSrc) != len(dstSteps) {
			_ = srcReadTx.Rollback()
			t.Fatalf("ledger parity mismatch for %s: sqlite(canon)=%v postgres=%v", ledger, canonSrc, dstSteps)
		}
		for step := range canonSrc {
			if !dstSteps[step] {
				_ = srcReadTx.Rollback()
				t.Fatalf("ledger parity mismatch for %s: step %q in sqlite(canon) but not postgres", ledger, step)
			}
		}
	}
	_ = srcReadTx.Rollback()

	// 2. Full commit run (all 129 Ent tables + M2M join + all 26 non-Ent tables).
	report, err := Run(ctx, src, dst, Options{
		Logf: func(format string, args ...any) { t.Logf("[full-run] "+format, args...) },
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !report.Committed {
		t.Fatal("expected report.Committed == true")
	}

	byTable := make(map[string]TableReport, len(report.Tables))
	posByTable := make(map[string]int, len(report.Tables))
	for i, tr := range report.Tables {
		byTable[tr.Table] = tr
		posByTable[tr.Table] = i
	}
	// Verify non-Ent FK ordering in the executed plan: artifact -> artifact_version -> artifact_file.
	if posByTable["artifact"] >= posByTable["artifact_version"] {
		t.Errorf("artifact (pos %d) did not precede artifact_version (pos %d)", posByTable["artifact"], posByTable["artifact_version"])
	}
	if posByTable["artifact_version"] >= posByTable["artifact_file"] {
		t.Errorf("artifact_version (pos %d) did not precede artifact_file (pos %d)", posByTable["artifact_version"], posByTable["artifact_file"])
	}

	// Every Ent entity table (all 129) must be copied with StatusOK.
	for _, et := range ent.EntityTables {
		tr, ok := byTable[et.Table]
		if !ok {
			t.Errorf("report missing Ent table %s", et.Table)
			continue
		}
		if tr.Status != StatusOK {
			t.Errorf("Ent table %s: got status %q, want %q", et.Table, tr.Status, StatusOK)
		}
	}

	wantCounts := map[string]int{
		"users":                        2,
		"projects":                     1,
		"agents":                       1,
		"groups":                       2,
		"group_child_groups":           1,
		"hub_encryption_policy":        1,
		"conduit_principal_epochs":     1,
		"lifecycle_hook_agent_phases":  1,
		"webchat_thread":               1,
		"webchat_conversation_context": 1,
		"webchat_thread_prefs":         1,
		"webchat_topic":                1,
		"webchat_read_state":           1,
		"webchat_user_prefs":           1,
		"webchat_dm":                   1,
		"webchat_attachment":           1,
		"webchat_message_attachment":   1,
		"webchat_message_ext":          1,
		"webchat_mention":              1,
		"webchat_scheduled_message":    1,
		"webchat_message_star":         1,
		"artifact":                     1,
		"artifact_blob":                1,
		"artifact_event":               1,
		"artifact_delivery_redemption": 1,
		"artifact_version":             1,
		"artifact_grant":               1,
		"artifact_message_ref":         1,
		"artifact_review_session":      1,
		"artifact_review_draft":        1,
		"artifact_review_request":      1,
		"artifact_file":                1,
	}
	for tbl, want := range wantCounts {
		tr, ok := byTable[tbl]
		if !ok {
			t.Errorf("report missing table %s", tbl)
			continue
		}
		if tr.Status != StatusOK || tr.Source != want || tr.Target != want {
			t.Errorf("%s: got %+v, want status=ok source=%d target=%d", tbl, tr, want, want)
		}
	}
	for _, ledger := range []string{"webchat_migrations", "artifact_migrations"} {
		tr, ok := byTable[ledger]
		if !ok {
			t.Errorf("report missing ledger table %s", ledger)
			continue
		}
		if tr.Status != StatusOK || tr.Note != "ledger" || tr.Source == 0 || tr.Target != tr.Source {
			t.Errorf("ledger %s: got %+v, want status=ok note=ledger source==target>0", ledger, tr)
		}
	}
	// AgentSessionMetrics holds 3 source rows with 1 sub-microsecond duplicate dropped.
	if tr, ok := byTable["agent_session_metrics"]; !ok || tr.Status != StatusOK || tr.Source != 3 || tr.Filtered != 1 || tr.Target != 2 {
		t.Errorf("agent_session_metrics: got %+v, want status=ok source=3 filtered=1 target=2", tr)
	}

	// Verify EntCopy round-trip (users, agents, session metrics, explicit-ID int entities, groups) + RawCopy M2M.
	gotUser, err := dst.User.Get(ctx, seed.user1ID)
	if err != nil {
		t.Fatalf("fetch migrated user: %v", err)
	}
	if gotUser.Email != "alice@example.com" || gotUser.Role != user.RoleAdmin {
		t.Errorf("migrated user = (%q, %q), want (alice@example.com, admin)", gotUser.Email, gotUser.Role)
	}

	gotAgent, err := dst.Agent.Get(ctx, seed.agentID)
	if err != nil {
		t.Fatalf("fetch migrated agent: %v", err)
	}
	if gotAgent.ProjectID != seed.projectID || gotAgent.Slug != "agent-p2" {
		t.Errorf("migrated agent = (%v, %q), want (%v, agent-p2)", gotAgent.ProjectID, gotAgent.Slug, seed.projectID)
	}
	for i, id := range seed.sessionMetricsIDs {
		m, err := dst.AgentSessionMetrics.Get(ctx, id)
		if err != nil {
			t.Fatalf("fetch migrated session metrics %d: %v", i, err)
		}
		if !m.StartedAt.Equal(seed.segmentStarts[i]) {
			t.Errorf("session metrics %d started_at = %v, want %v", i, m.StartedAt, seed.segmentStarts[i])
		}
	}
	if _, err := dst.AgentSessionMetrics.Get(ctx, seed.subMicroResendID); !ent.IsNotFound(err) {
		t.Errorf("sub-microsecond resend: got err %v, want not found", err)
	}
	gotEpoch, err := dst.ConduitPrincipalEpoch.Get(ctx, 42)
	if err != nil || gotEpoch.Epoch != 7 {
		t.Errorf("migrated conduit_principal_epoch id=42: got (%+v, %v), want epoch=7", gotEpoch, err)
	}
	gotPhase, err := dst.LifecycleHookAgentPhase.Get(ctx, 99)
	if err != nil || gotPhase.LastPhase != "running" {
		t.Errorf("migrated lifecycle_hook_agent_phase id=99: got (%+v, %v), want last_phase=running", gotPhase, err)
	}

	parentGroup, err := dst.Group.Get(ctx, seed.parentGroupID)
	if err != nil {
		t.Fatalf("fetch parent group: %v", err)
	}
	childIDs, err := parentGroup.QueryChildGroups().IDs(ctx)
	if err != nil {
		t.Fatalf("query child groups: %v", err)
	}
	if len(childIDs) != 1 || childIDs[0] != seed.childGroupID {
		t.Errorf("child group edges = %v, want [%v]", childIDs, seed.childGroupID)
	}

	// Verify sequence reset on hub_encryption_policy.id: inserting without SetID must get id=2.
	nextPol, err := dst.HubEncryptionPolicy.Create().
		SetGeneration(2).
		SetMinReaderVersion(2).
		SetAllowedWriteKids([]string{"k2"}).
		SetRequiredReadKids([]string{"k1", "k2"}).
		SetState(hubencryptionpolicy.StatePrepared).
		SetUpdatedAt(time.Now().UTC().Truncate(time.Microsecond)).
		Save(ctx)
	if err != nil {
		t.Fatalf("auto-ID insert into hub_encryption_policy after sequence reset failed: %v", err)
	}
	if nextPol.ID != 2 {
		t.Errorf("hub_encryption_policy next auto-ID = %d, want 2", nextPol.ID)
	}

	// Verify RawCopy webchat_thread round-trip (including timestamp µs conversion, A3).
	dstWebchat := hub.NewWebChatStore(dstDB, "postgres")
	threads, err := dstWebchat.GetThreads(ctx, seed.user1ID.String(), seed.projectRef, 10)
	if err != nil {
		t.Fatalf("fetch migrated webchat_thread: %v", err)
	}
	if len(threads) != 1 {
		t.Fatalf("migrated webchat_threads len = %d, want 1", len(threads))
	}
	if threads[0].AgentID != "agent-p1" || threads[0].LastMessageID != "msg-p1" {
		t.Errorf("migrated thread = %+v", threads[0])
	}
	wantActivity := seed.activityTime.UTC().Truncate(time.Microsecond)
	if !threads[0].LastActivityAt.Equal(wantActivity) {
		t.Errorf("webchat_thread last_activity_at = %v, want %v", threads[0].LastActivityAt, wantActivity)
	}

	// Verify RawCopy artifact + artifact_version round-trip (FK ordering, quoted "key", timestamps, A3).
	dstArtifacts := artifacts.NewStore(dstDB, "postgres")
	gotArt, err := dstArtifacts.GetArtifactByKey(ctx, "project", seed.projectRef, "user", seed.user1ID.String(), "design-doc")
	if err != nil {
		t.Fatalf("fetch migrated artifact by key: %v", err)
	}
	if gotArt.ID != seed.artifactID || gotArt.Title != "Phase 1 Design" || gotArt.CurrentSeq != 1 {
		t.Errorf("migrated artifact = %+v", gotArt)
	}
	if !gotArt.CreatedAt.Equal(seed.artifactTime.UTC().Truncate(time.Microsecond)) {
		t.Errorf("artifact created_at = %v, want %v", gotArt.CreatedAt, seed.artifactTime.UTC().Truncate(time.Microsecond))
	}
	var verCount int
	if err := dstDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM artifact_version WHERE id = $1 AND artifact_id = $2`,
		seed.versionID, seed.artifactID).Scan(&verCount); err != nil || verCount != 1 {
		t.Errorf("migrated artifact_version lookup count = %d (err=%v), want 1", verCount, err)
	}

	// Verify typed round-trips for BOOLEAN, BIGINT, and TIMESTAMPTZ across non-Ent tables.
	var showState, showA2A, muted bool
	if err := dstDB.QueryRowContext(ctx,
		`SELECT show_state_changes, show_agent_to_agent, muted FROM webchat_thread_prefs WHERE user_id = $1 AND project_id = $2 AND agent_id = $3`,
		seed.user1ID.String(), seed.projectRef, "agent-p1",
	).Scan(&showState, &showA2A, &muted); err != nil || !showState || !showA2A || !muted {
		t.Errorf("webchat_thread_prefs booleans = (%v, %v, %v, err=%v), want (true, true, true, nil)", showState, showA2A, muted, err)
	}
	var wake bool
	var fireAt time.Time
	if err := dstDB.QueryRowContext(ctx,
		`SELECT wake, fire_at FROM webchat_scheduled_message WHERE id = 'sched-p3'`,
	).Scan(&wake, &fireAt); err != nil || !wake || !fireAt.Equal(wantActivity) {
		t.Errorf("webchat_scheduled_message = (wake=%v, fire_at=%v, err=%v), want (true, %v, nil)", wake, fireAt, err, wantActivity)
	}
	var fileSize int64
	var fileReceived bool
	if err := dstDB.QueryRowContext(ctx,
		`SELECT size, received FROM artifact_file WHERE version_id = $1 AND path = 'README.md'`,
		seed.versionID,
	).Scan(&fileSize, &fileReceived); err != nil || fileSize != 128 || !fileReceived {
		t.Errorf("artifact_file = (size=%d, received=%v, err=%v), want (128, true, nil)", fileSize, fileReceived, err)
	}
	var dirty bool
	if err := dstDB.QueryRowContext(ctx,
		`SELECT dirty FROM artifact_review_session WHERE artifact_id = $1 AND session_id = 'sess-p3'`,
		seed.artifactID,
	).Scan(&dirty); err != nil || !dirty {
		t.Errorf("artifact_review_session dirty = (%v, err=%v), want (true, nil)", dirty, err)
	}
	t.Log("A3 confirmed: all 14 webchat_* and 12 artifact* tables migrated and typed round-trips passed")

	// 4. Empty-target refusal on a second run.
	_, err = Run(ctx, src, dst, Options{AllowPhase1Slice: true})
	if err == nil || !strings.Contains(err.Error(), "target database already contains Hub data") {
		t.Fatalf("second run error = %v, want non-empty target refusal", err)
	}

	// 5. Mid-copy failure rollback on a fresh schema leaves target data tables empty.
	dstDSN2 := newIsolatedPostgresSchema(t, baseDSN)
	dst2, err := entc.OpenPostgres(dstDSN2, entc.PoolConfig{MaxOpenConns: 10, MaxIdleConns: 5})
	if err != nil {
		t.Fatalf("open second postgres: %v", err)
	}
	defer func() { _ = dst2.Close() }()
	if err := entc.AutoMigrate(ctx, dst2); err != nil {
		t.Fatalf("auto-migrate second postgres: %v", err)
	}

	_, err = Run(ctx, src, dst2, Options{
		AllowPhase1Slice: true,
		injectAfterTable: "users",
	})
	if err == nil || !strings.Contains(err.Error(), "injected test failure") {
		t.Fatalf("injected failure run error = %v, want injected error", err)
	}
	if n, err := dst2.User.Query().Count(ctx); err != nil || n != 0 {
		t.Fatalf("after mid-copy rollback: dst2 users count = %d (err=%v), want 0", n, err)
	}

	// 6. Phase 3 ledger currency and replace semantics against Postgres.
	t.Run("Phase3_LedgerCurrencyAndReplace", func(t *testing.T) {
		runLedgerCase := func(t *testing.T, mutateSQL string) (*sql.DB, error) {
			t.Helper()
			caseDir := t.TempDir()
			caseSrcPath := filepath.Join(caseDir, "hub.db")
			seedPhase1SQLiteSource(t, ctx, caseSrcPath)
			if mutateSQL != "" {
				rw, err := entc.OpenSQLite("file:"+caseSrcPath+"?cache=shared", entc.PoolConfig{MaxOpenConns: 1})
				if err != nil {
					t.Fatalf("open sqlite rw: %v", err)
				}
				drv, _ := entc.SQLDriver(rw.Driver())
				if _, err := drv.DB().ExecContext(ctx, mutateSQL); err != nil {
					_ = rw.Close()
					t.Fatalf("mutate sqlite ledger (%s): %v", mutateSQL, err)
				}
				_ = rw.Close()
			}
			roSrc, err := entc.OpenSQLiteReadOnly("file:" + caseSrcPath + "?cache=shared")
			if err != nil {
				t.Fatalf("open sqlite ro: %v", err)
			}
			t.Cleanup(func() { _ = roSrc.Close() })

			caseDSN := newIsolatedPostgresSchema(t, baseDSN)
			caseDst, err := entc.OpenPostgres(caseDSN, entc.PoolConfig{MaxOpenConns: 5, MaxIdleConns: 2})
			if err != nil {
				t.Fatalf("open case postgres: %v", err)
			}
			t.Cleanup(func() { _ = caseDst.Close() })
			if err := entc.AutoMigrate(ctx, caseDst); err != nil {
				t.Fatalf("auto-migrate case postgres: %v", err)
			}
			_, runErr := Run(ctx, roSrc, caseDst, Options{AllowPhase1Slice: true})
			dDrv, _ := entc.SQLDriver(caseDst.Driver())
			return dDrv.DB(), runErr
		}

		t.Run("0012_sponsor_backfill_preserved", func(t *testing.T) {
			caseDstDB, err := runLedgerCase(t, `INSERT INTO artifact_migrations (name, applied_at) VALUES ('0012_sponsor_backfill', '2026-06-15T12:00:00.000000000Z')`)
			if err != nil {
				t.Fatalf("expected migration with 0012_sponsor_backfill to succeed, got: %v", err)
			}
			steps, err := readPostgresLedgerSteps(ctx, caseDstDB, "artifact_migrations")
			if err != nil {
				t.Fatalf("read target artifact_migrations: %v", err)
			}
			if !steps["0012_sponsor_backfill"] {
				t.Errorf("expected 0012_sponsor_backfill to be preserved in target artifact_migrations")
			}
		})

		t.Run("0014_review_ladder_deferred_omitted", func(t *testing.T) {
			caseDstDB, err := runLedgerCase(t, `DELETE FROM artifact_migrations WHERE name = '0014_review_ladder'`)
			if err != nil {
				t.Fatalf("expected migration with deferred 0014_review_ladder to succeed, got: %v", err)
			}
			steps, err := readPostgresLedgerSteps(ctx, caseDstDB, "artifact_migrations")
			if err != nil {
				t.Fatalf("read target artifact_migrations: %v", err)
			}
			if steps["0014_review_ladder"] {
				t.Errorf("expected deferred 0014_review_ladder to be absent from target artifact_migrations after replace")
			}
		})

		t.Run("missing_required_schema_step_refused", func(t *testing.T) {
			caseDstDB, err := runLedgerCase(t, `DELETE FROM artifact_migrations WHERE name = '0016_review_requests'`)
			if err == nil || !strings.Contains(err.Error(), "start the Hub once") || !strings.Contains(err.Error(), "0016_review_requests") {
				t.Fatalf("expected missing schema step refusal, got: %v", err)
			}
			var n int
			if qErr := caseDstDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n); qErr != nil || n != 0 {
				t.Errorf("expected empty target after refusal, got users=%d err=%v", n, qErr)
			}
		})

		t.Run("unknown_future_step_refused", func(t *testing.T) {
			caseDstDB, err := runLedgerCase(t, `INSERT INTO webchat_migrations (name, completed_at) VALUES ('9999_future_step', '2026-06-15T12:00:00Z')`)
			if err == nil || !strings.Contains(err.Error(), "newer scion") || !strings.Contains(err.Error(), "9999_future_step") {
				t.Fatalf("expected newer scion refusal, got: %v", err)
			}
			var n int
			if qErr := caseDstDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n); qErr != nil || n != 0 {
				t.Errorf("expected empty target after refusal, got users=%d err=%v", n, qErr)
			}
		})
	})
}

type phase1Seed struct {
	user1ID           uuid.UUID
	user2ID           uuid.UUID
	projectID         uuid.UUID
	agentID           uuid.UUID
	parentGroupID     uuid.UUID
	childGroupID      uuid.UUID
	sessionMetricsIDs [2]uuid.UUID
	segmentStarts     [2]time.Time
	subMicroResendID  uuid.UUID
	projectRef        string
	artifactID        string
	versionID         string
	activityTime      time.Time
	artifactTime      time.Time
}

func seedPhase1SQLiteSource(t *testing.T, ctx context.Context, path string) phase1Seed {
	t.Helper()
	c, err := entc.OpenSQLite("file:"+path+"?cache=shared", entc.PoolConfig{MaxOpenConns: 1})
	if err != nil {
		t.Fatalf("open sqlite for seeding: %v", err)
	}
	defer func() { _ = c.Close() }()
	if err := entc.AutoMigrate(ctx, c); err != nil {
		t.Fatalf("auto-migrate sqlite source: %v", err)
	}

	drv, ok := entc.SQLDriver(c.Driver())
	if !ok {
		t.Fatal("sqlite driver not sql")
	}
	db := drv.DB()

	artStore := artifacts.NewStore(db, "sqlite")
	if err := artStore.Init(ctx); err != nil {
		t.Fatalf("init sqlite artifacts: %v", err)
	}
	wcStore := hub.NewWebChatStore(db, "sqlite")
	if err := wcStore.Init(); err != nil {
		t.Fatalf("init sqlite webchat: %v", err)
	}

	cest := time.FixedZone("CEST", 2*3600)
	now := time.Now().UTC().Truncate(time.Second)
	segStart := now.Add(-time.Hour).Add(123456 * time.Microsecond)
	seed := phase1Seed{
		user1ID:           uuid.New(),
		user2ID:           uuid.New(),
		projectID:         uuid.New(),
		agentID:           uuid.New(),
		parentGroupID:     uuid.New(),
		childGroupID:      uuid.New(),
		sessionMetricsIDs: [2]uuid.UUID{uuid.New(), uuid.New()},
		segmentStarts:     [2]time.Time{segStart, segStart.Add(30 * time.Minute)},
		subMicroResendID:  uuid.New(),
		projectRef:        uuid.New().String(),
		artifactID:        uuid.New().String(),
		versionID:         uuid.New().String(),
		activityTime:      time.Date(2026, 6, 15, 11, 22, 33, 456789123, cest),
		artifactTime:      time.Date(2026, 6, 15, 12, 34, 56, 789123456, cest),
	}

	if err := c.User.Create().
		SetID(seed.user1ID).SetEmail("alice@example.com").SetDisplayName("Alice").
		SetRole(user.RoleAdmin).SetStatus(user.StatusActive).SetCreated(now).
		Exec(ctx); err != nil {
		t.Fatalf("seed user1: %v", err)
	}
	if err := c.User.Create().
		SetID(seed.user2ID).SetEmail("bob@example.com").SetDisplayName("Bob").
		SetRole(user.RoleMember).SetStatus(user.StatusActive).SetCreated(now).
		Exec(ctx); err != nil {
		t.Fatalf("seed user2: %v", err)
	}

	if err := c.Project.Create().
		SetID(seed.projectID).SetName("Demo").SetSlug("demo").
		SetOwnerID(seed.user1ID.String()).SetCreated(now).SetUpdated(now).
		Exec(ctx); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	if err := c.Agent.Create().
		SetID(seed.agentID).SetSlug("agent-p2").SetName("Agent Phase 2").
		SetProjectID(seed.projectID).SetStatus(agent.StatusRunning).
		SetCreatedBy(seed.user1ID).SetOwnerID(seed.user2ID).SetCreated(now).SetUpdated(now).
		Exec(ctx); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	for i, id := range seed.sessionMetricsIDs {
		if err := c.AgentSessionMetrics.Create().
			SetID(id).SetAgentID(seed.agentID.String()).SetProjectID(seed.projectID.String()).
			SetSessionID("session-1").SetStartedAt(seed.segmentStarts[i]).SetTurnCount(i + 1).
			SetCreatedAt(now).
			Exec(ctx); err != nil {
			t.Fatalf("seed session metrics %d: %v", i, err)
		}
	}
	if err := c.AgentSessionMetrics.Create().
		SetID(seed.subMicroResendID).SetAgentID(seed.agentID.String()).SetProjectID(seed.projectID.String()).
		SetSessionID("session-1").SetStartedAt(segStart.Add(400 * time.Nanosecond)).SetTurnCount(9).
		SetCreatedAt(now.Add(time.Second)).
		Exec(ctx); err != nil {
		t.Fatalf("seed sub-microsecond resend: %v", err)
	}
	if err := c.ConduitPrincipalEpoch.Create().
		SetID(42).SetPrincipalKind("agent").SetPrincipalID(seed.agentID.String()).SetEpoch(7).
		Exec(ctx); err != nil {
		t.Fatalf("seed conduit_principal_epoch: %v", err)
	}
	if err := c.LifecycleHookAgentPhase.Create().
		SetID(99).SetAgentID(seed.agentID.String()).SetLastPhase("running").SetUpdatedAt(now).
		Exec(ctx); err != nil {
		t.Fatalf("seed lifecycle_hook_agent_phase: %v", err)
	}

	if err := c.Group.Create().
		SetID(seed.parentGroupID).SetName("Parent").SetSlug("parent").
		SetGroupType(group.GroupTypeExplicit).SetOwnerID(seed.user1ID).SetCreated(now).SetUpdated(now).
		Exec(ctx); err != nil {
		t.Fatalf("seed parent group: %v", err)
	}
	if err := c.Group.Create().
		SetID(seed.childGroupID).SetName("Child").SetSlug("child").
		SetGroupType(group.GroupTypeExplicit).SetOwnerID(seed.user1ID).SetCreated(now).SetUpdated(now).
		Exec(ctx); err != nil {
		t.Fatalf("seed child group: %v", err)
	}
	if err := c.Group.UpdateOneID(seed.parentGroupID).AddChildGroupIDs(seed.childGroupID).Exec(ctx); err != nil {
		t.Fatalf("link child group: %v", err)
	}

	if err := c.HubEncryptionPolicy.Create().
		SetID(1).
		SetGeneration(1).
		SetMinReaderVersion(2).
		SetAllowedWriteKids([]string{"k1"}).
		SetRequiredReadKids([]string{"k1"}).
		SetState(hubencryptionpolicy.StateVerified).
		SetUpdatedAt(now).
		Exec(ctx); err != nil {
		t.Fatalf("seed hub_encryption_policy: %v", err)
	}

	if err := wcStore.TouchThread(ctx, seed.user1ID.String(), seed.projectRef, "agent-p1", "msg-p1", seed.activityTime); err != nil {
		t.Fatalf("seed webchat_thread: %v", err)
	}

	// Seed the remaining 12 non-ledger webchat_* tables (webchat_migrations is
	// populated by wcStore.Init()).
	tsRFC := seed.activityTime.Format(time.RFC3339Nano)
	tsArt := seed.artifactTime.UTC().Format("2006-01-02T15:04:05.000000000Z")
	webchatSeeds := []struct {
		name string
		sql  string
		args []any
	}{
		{
			"webchat_conversation_context",
			`INSERT INTO webchat_conversation_context (user_id, project_id, agent_id, last_channel, last_message_at) VALUES (?, ?, ?, ?, ?)`,
			[]any{seed.user1ID.String(), seed.projectRef, "agent-p1", "web", tsRFC},
		},
		{
			"webchat_thread_prefs",
			`INSERT INTO webchat_thread_prefs (user_id, project_id, agent_id, visibility_mode, show_state_changes, show_agent_to_agent, muted) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			[]any{seed.user1ID.String(), seed.projectRef, "agent-p1", "all", 1, 1, 1},
		},
		{
			"webchat_topic",
			`INSERT INTO webchat_topic (id, project_id, name, is_general, default_agent, conversation_id, created_by, created_at, last_message_id, last_activity_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{"topic-p3", seed.projectRef, "general", 1, "agent-p1", "conv-p3", seed.user1ID.String(), tsRFC, "msg-p1", tsRFC},
		},
		{
			"webchat_read_state",
			`INSERT INTO webchat_read_state (user_id, conversation_key, last_read_message_id, last_read_at, pinned, muted) VALUES (?, ?, ?, ?, ?, ?)`,
			[]any{seed.user1ID.String(), "topic:topic-p3", "msg-p1", tsRFC, 1, 1},
		},
		{
			"webchat_user_prefs",
			`INSERT INTO webchat_user_prefs (user_id, space_sort_mode, space_order, thread_sort_mode, thread_order, thread_groups, thread_groups_migrated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			[]any{seed.user1ID.String(), "activity", `["p1"]`, "activity", `["t1"]`, `[]`, tsRFC},
		},
		{
			"webchat_dm",
			`INSERT INTO webchat_dm (conversation_key, participant_id, peer_id, peer_kind, last_message_id, last_activity_at) VALUES (?, ?, ?, ?, ?, ?)`,
			[]any{"dm:u1:u2", seed.user1ID.String(), seed.user2ID.String(), "user", "msg-p1", tsRFC},
		},
		{
			"webchat_attachment",
			`INSERT INTO webchat_attachment (id, project_id, filename, mime_type, size, uploaded_by, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			[]any{"att-p3", seed.projectRef, "notes.txt", "text/plain", int64(4096), seed.user1ID.String(), tsRFC},
		},
		{
			"webchat_message_attachment",
			`INSERT INTO webchat_message_attachment (message_id, attachment_id) VALUES (?, ?)`,
			[]any{"msg-p1", "att-p3"},
		},
		{
			"webchat_message_ext",
			`INSERT INTO webchat_message_ext (message_id, reply_to_id, edited_at, deleted_at) VALUES (?, ?, ?, ?)`,
			[]any{"msg-p1", "msg-p0", tsRFC, nil},
		},
		{
			"webchat_mention",
			`INSERT INTO webchat_mention (user_id, conversation_key, message_id) VALUES (?, ?, ?)`,
			[]any{seed.user2ID.String(), "topic:topic-p3", "msg-p1"},
		},
		{
			"webchat_scheduled_message",
			`INSERT INTO webchat_scheduled_message (id, sender_user_id, conversation_key, project_id, content, idempotency_key, fire_at, wake, status, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{"sched-p3", seed.user1ID.String(), "topic:topic-p3", seed.projectRef, "hello later", "idem-p3", tsRFC, 1, "pending", tsRFC, tsRFC},
		},
		{
			"webchat_message_star",
			`INSERT INTO webchat_message_star (user_id, message_id, conversation_key, project_id, starred_at) VALUES (?, ?, ?, ?, ?)`,
			[]any{seed.user1ID.String(), "msg-p1", "topic:topic-p3", seed.projectRef, tsRFC},
		},
	}
	for _, s := range webchatSeeds {
		if _, err := db.ExecContext(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed %s: %v", s.name, err)
		}
	}

	art := &artifacts.Artifact{
		ID:         seed.artifactID,
		ScopeKind:  "project",
		ScopeRef:   seed.projectRef,
		OwnerKind:  "user",
		OwnerRef:   seed.user1ID.String(),
		Key:        "design-doc",
		Title:      "Phase 1 Design",
		CurrentSeq: 1,
		CreatedAt:  seed.artifactTime,
		UpdatedAt:  seed.artifactTime,
	}
	ver := &artifacts.Version{
		ID:            seed.versionID,
		ArtifactID:    seed.artifactID,
		Seq:           1,
		Kind:          "document",
		EntryPath:     "README.md",
		Note:          "initial",
		TotalBytes:    128,
		FileCount:     1,
		CreatedByKind: "user",
		CreatedByRef:  seed.user1ID.String(),
		CreatedAt:     seed.artifactTime,
		State:         "ready",
	}
	files := []artifacts.File{
		{
			VersionID: seed.versionID,
			Path:      "README.md",
			Size:      128,
			SHA256:    strings.Repeat("a", 64),
			MediaType: "text/markdown",
		},
	}
	if err := artStore.CreatePublished(ctx, art, ver, files, nil); err != nil {
		t.Fatalf("seed artifact + artifact_version + artifact_file: %v", err)
	}

	// Seed the remaining 8 non-ledger artifact* tables (artifact_migrations is
	// populated by artStore.Init()).
	artifactSeeds := []struct {
		name string
		sql  string
		args []any
	}{
		{
			"artifact_blob",
			`INSERT INTO artifact_blob (sha256, touched_at, unreferenced_since, generation) VALUES (?, ?, ?, ?)`,
			[]any{strings.Repeat("a", 64), tsArt, nil, int64(42)},
		},
		{
			"artifact_event",
			`INSERT INTO artifact_event (id, artifact_id, at, action, actor_kind, actor_ref, authority, detail) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{"evt-p3", seed.artifactID, tsArt, "publish", "user", seed.user1ID.String(), "owner", `{"seq":1}`},
		},
		{
			"artifact_delivery_redemption",
			`INSERT INTO artifact_delivery_redemption (nonce, redeemed_at) VALUES (?, ?)`,
			[]any{"nonce-p3", tsArt},
		},
		{
			"artifact_grant",
			`INSERT INTO artifact_grant (id, artifact_id, subject_kind, subject_ref, permission, created_by_ref, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			[]any{"grant-p3", seed.artifactID, "user", seed.user2ID.String(), "read", seed.user1ID.String(), tsArt},
		},
		{
			"artifact_message_ref",
			`INSERT INTO artifact_message_ref (message_id, artifact_id, seq) VALUES (?, ?, ?)`,
			[]any{"msg-p1", seed.artifactID, 1},
		},
		{
			"artifact_review_session",
			`INSERT INTO artifact_review_session (artifact_id, principal_kind, principal_ref, session_id, base_seq, started_at, last_seen_at, last_edit_at, dirty) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{seed.artifactID, "user", seed.user2ID.String(), "sess-p3", 1, tsArt, tsArt, tsArt, 1},
		},
		{
			"artifact_review_draft",
			`INSERT INTO artifact_review_draft (artifact_id, principal_kind, principal_ref, rev, base_seq, entry_path, body, note, created_at, updated_at, client_saved_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{seed.artifactID, "user", seed.user2ID.String(), 1, 1, "README.md", "draft body", "draft note", tsArt, tsArt, tsArt},
		},
		{
			"artifact_review_request",
			`INSERT INTO artifact_review_request (id, artifact_id, reviewer_kind, reviewer_ref, requester_kind, requester_ref, requested_seq, note, access, state, response_note, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{"revreq-p3", seed.artifactID, "user", seed.user2ID.String(), "user", seed.user1ID.String(), 1, "please review", "comment", "open", "", tsArt, tsArt},
		},
	}
	for _, s := range artifactSeeds {
		if _, err := db.ExecContext(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed %s: %v", s.name, err)
		}
	}

	return seed
}

func newIsolatedPostgresSchema(t *testing.T, baseDSN string) string {
	t.Helper()
	ctx := context.Background()

	admin, err := sql.Open("pgx", baseDSN)
	if err != nil {
		t.Fatalf("open admin postgres: %v", err)
	}
	defer func() { _ = admin.Close() }()

	schema := "srv_mig_p1_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.ExecContext(ctx, `CREATE SCHEMA "`+schema+`"`); err != nil {
		t.Fatalf("create isolated schema %s: %v", schema, err)
	}
	t.Cleanup(func() {
		cleanupDB, err := sql.Open("pgx", baseDSN)
		if err != nil {
			return
		}
		defer func() { _ = cleanupDB.Close() }()
		_, _ = cleanupDB.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS "`+schema+`" CASCADE`)
	})

	u, err := url.Parse(baseDSN)
	if err != nil {
		t.Fatalf("parse SCION_TEST_POSTGRES_URL: %v", err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}
