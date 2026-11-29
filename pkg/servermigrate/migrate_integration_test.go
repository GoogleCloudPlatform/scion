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
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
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

	// 1. Default Run (AllowPhase1Slice: false) must refuse to commit and roll back.
	partialReport, err := Run(ctx, src, dst, Options{
		Logf: func(format string, args ...any) { t.Logf("[default-run] "+format, args...) },
	})
	if !errors.Is(err, ErrPhase1Incomplete) {
		t.Fatalf("default Run error = %v, want ErrPhase1Incomplete", err)
	}
	if partialReport == nil || partialReport.Committed {
		t.Fatalf("default Run report Committed = %v, want false", partialReport != nil && partialReport.Committed)
	}
	if n, err := dst.User.Query().Count(ctx); err != nil || n != 0 {
		t.Fatalf("after rolled-back default Run: dst users count = %d (err=%v), want 0", n, err)
	}

	// 2. Confirm Assumptions A1 and A2 on the freshly initialized target schema.
	dstDrv, ok := entc.SQLDriver(dst.Driver())
	if !ok {
		t.Fatal("destination driver not sql")
	}
	dstDB := dstDrv.DB()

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

	// 3. Phase 1 vertical slice commit run.
	report, err := Run(ctx, src, dst, Options{
		AllowPhase1Slice: true,
		Logf:             func(format string, args ...any) { t.Logf("[phase1-run] "+format, args...) },
	})
	if err != nil {
		t.Fatalf("Phase 1 Run failed: %v", err)
	}
	if !report.Committed {
		t.Fatal("expected report.Committed == true")
	}

	byTable := make(map[string]TableReport, len(report.Tables))
	for _, tr := range report.Tables {
		byTable[tr.Table] = tr
	}
	wantCounts := map[string]int{
		"users":                 2,
		"groups":                2,
		"group_child_groups":    1,
		"hub_encryption_policy": 1,
		"webchat_thread":        1,
		"artifact":              1,
		"artifact_version":      1,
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

	// Verify EntCopy round-trip (users, groups, hub_encryption_policy) + RawCopy M2M (group_child_groups).
	gotUser, err := dst.User.Get(ctx, seed.user1ID)
	if err != nil {
		t.Fatalf("fetch migrated user: %v", err)
	}
	if gotUser.Email != "alice@example.com" || gotUser.Role != user.RoleAdmin {
		t.Errorf("migrated user = (%q, %q), want (alice@example.com, admin)", gotUser.Email, gotUser.Role)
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
	t.Log("A3 confirmed: store-API-written SQLite TEXT timestamps in webchat_thread, artifact, and artifact_version parsed and round-tripped cleanly")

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
}

type phase1Seed struct {
	user1ID       uuid.UUID
	user2ID       uuid.UUID
	parentGroupID uuid.UUID
	childGroupID  uuid.UUID
	projectRef    string
	artifactID    string
	versionID     string
	activityTime  time.Time
	artifactTime  time.Time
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
	seed := phase1Seed{
		user1ID:       uuid.New(),
		user2ID:       uuid.New(),
		parentGroupID: uuid.New(),
		childGroupID:  uuid.New(),
		projectRef:    uuid.New().String(),
		artifactID:    uuid.New().String(),
		versionID:     uuid.New().String(),
		activityTime:  time.Date(2026, 6, 15, 11, 22, 33, 456789123, cest),
		artifactTime:  time.Date(2026, 6, 15, 12, 34, 56, 789123456, cest),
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
		FileCount:     0,
		CreatedByKind: "user",
		CreatedByRef:  seed.user1ID.String(),
		CreatedAt:     seed.artifactTime,
		State:         "ready",
	}
	if err := artStore.CreatePublished(ctx, art, ver, nil, nil); err != nil {
		t.Fatalf("seed artifact + artifact_version: %v", err)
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
