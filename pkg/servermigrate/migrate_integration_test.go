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
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/group"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/hubencryptionpolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/migrate"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/user"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
)

const (
	markerSecretCiphertext = "SECRET-MARKER-CIPHERTEXT-10104"
	markerBrokerSecretKey  = "SECRET-MARKER-BROKER-KEY-10104"
	markerAPIKeyHash       = "SECRET-MARKER-APIKEY-HASH-10104"
	markerRedemptionNonce  = "SECRET-MARKER-REDEMPTION-NONCE-10104"
)

// TestServerMigrate_AllTables_Postgres verifies the complete Hub SQLite ->
// PostgreSQL migration end to end against PostgreSQL (§6.2, §11):
//   - Assumptions A1 (all 6 Increment columns discovered by pg_get_serial_sequence),
//     A2 (fresh AutoMigrate + Init leaves all non-ledger tables at 0 rows), and
//     A3 (store-API-written SQLite TEXT timestamps parse cleanly)
//   - Ledger parity between fresh SQLite Init() and fresh Postgres Init()
//   - Every table in the Plan (all 129 Ent tables, group_child_groups, 14 webchat_*,
//     12 artifact*) seeded with >= 1 row and migrated with StatusOK
//   - Typed round-trip read-back via Ent and non-Ent stores (time µs, bool, JSON,
//     bytes, uuid, int64)
//   - Sequence resets for all 6 Increment columns (max+1 on non-empty, 1 on empty)
//   - Empty-target refusal on second run
//   - Mid-copy failure rollback leaving all target data tables with 0 rows
//   - Ledger currency & replace semantics (0012_sponsor_backfill, 0014_review_ladder,
//     missing required schema step, unknown future step)
//   - Preflights: live hub_instances heartbeat refused vs --source-running-ok,
//     newer hub_instances.version refused
//   - Secret-marker scan across stdout, FormatTable, JSON report, and forced
//     unique-violation error text
func TestServerMigrate_AllTables_Postgres(t *testing.T) {
	baseDSN := os.Getenv("SCION_TEST_POSTGRES_URL")
	if baseDSN == "" {
		baseDSN = os.Getenv("SCION_PG_TEST_DSN")
	}
	if baseDSN == "" {
		t.Skip("SCION_TEST_POSTGRES_URL (or SCION_PG_TEST_DSN) not set; skipping Postgres integration test")
	}
	ctx := context.Background()

	// Seed SQLite source with at least one row in every table of the Plan.
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "hub.db")
	seed := seedAllTablesSQLiteSource(t, ctx, srcPath)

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

	// Ledger parity: fresh SQLite Init() ledger sets must equal fresh Postgres Init() ledger sets.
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

	// 2. Full commit run across all tables, capturing all emitted output for secret-marker scan.
	var capturedLogs bytes.Buffer
	report, err := Run(ctx, src, dst, Options{
		currentVersion: "v0.5.0",
		Logf: func(format string, args ...any) {
			line := fmt.Sprintf(format, args...)
			capturedLogs.WriteString(line + "\n")
			t.Logf("[all-tables] %s", line)
		},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !report.Committed {
		t.Fatal("expected report.Committed == true")
	}

	// Verify report FormatTable and JSON serialization, and scan all output for secret markers.
	var tableBuf bytes.Buffer
	report.FormatTable(&tableBuf)
	jsonBytes, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("json.Marshal(report): %v", err)
	}
	var decodedReport Report
	if err := json.Unmarshal(jsonBytes, &decodedReport); err != nil {
		t.Fatalf("json.Unmarshal(report): %v", err)
	}
	if !decodedReport.Committed || len(decodedReport.Tables) != len(report.Tables) || len(decodedReport.Sequences) != len(report.Sequences) {
		t.Errorf("JSON round-trip mismatch: got committed=%v tables=%d seqs=%d",
			decodedReport.Committed, len(decodedReport.Tables), len(decodedReport.Sequences))
	}
	allOutput := capturedLogs.String() + "\n" + tableBuf.String() + "\n" + string(jsonBytes)
	for _, marker := range []string{markerSecretCiphertext, markerBrokerSecretKey, markerAPIKeyHash, markerRedemptionNonce} {
		if strings.Contains(allOutput, marker) {
			t.Errorf("secret marker %q leaked into migration output/report", marker)
		}
	}

	// Every single table in the Plan must be StatusOK with >= 1 row seeded and migrated.
	byTable := make(map[string]TableReport, len(report.Tables))
	posByTable := make(map[string]int, len(report.Tables))
	for i, tr := range report.Tables {
		byTable[tr.Table] = tr
		posByTable[tr.Table] = i
		if tr.Status != StatusOK {
			t.Errorf("table %s: got status %q, want %q", tr.Table, tr.Status, StatusOK)
		}
		if tr.Source < 1 {
			t.Errorf("table %s: source count = %d, want >= 1 (every table in Plan must be seeded)", tr.Table, tr.Source)
		}
		if tr.Target != tr.Source-tr.Filtered {
			t.Errorf("table %s: target=%d != source(%d)-filtered(%d)", tr.Table, tr.Target, tr.Source, tr.Filtered)
		}
	}
	if len(report.Tables) != len(plan.Tables) {
		t.Errorf("report tables = %d, want plan tables = %d", len(report.Tables), len(plan.Tables))
	}
	if len(report.Sequences) < len(wantSeqs) {
		t.Errorf("report sequences = %d, want >= %d", len(report.Sequences), len(wantSeqs))
	}

	// Verify non-Ent FK ordering in the executed plan: artifact -> artifact_version -> artifact_file.
	if posByTable["artifact"] >= posByTable["artifact_version"] {
		t.Errorf("artifact (pos %d) did not precede artifact_version (pos %d)", posByTable["artifact"], posByTable["artifact_version"])
	}
	if posByTable["artifact_version"] >= posByTable["artifact_file"] {
		t.Errorf("artifact_version (pos %d) did not precede artifact_file (pos %d)", posByTable["artifact_version"], posByTable["artifact_file"])
	}

	// AgentSessionMetrics holds 3 source rows with 1 sub-microsecond duplicate dropped.
	if tr, ok := byTable["agent_session_metrics"]; !ok || tr.Status != StatusOK || tr.Source != 3 || tr.Filtered != 1 || tr.Target != 2 {
		t.Errorf("agent_session_metrics: got %+v, want status=ok source=3 filtered=1 target=2", tr)
	}

	// 3. Typed round-trip verification across Ent (uuid, enum, time, JSON, bytes, int64, bool) and non-Ent stores.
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
	gotSecret, err := dst.Secret.Get(ctx, seed.secretID)
	if err != nil {
		t.Fatalf("fetch migrated secret: %v", err)
	}
	if gotSecret.EncryptedValue != markerSecretCiphertext || !gotSecret.AllowProgeny {
		t.Errorf("migrated secret mismatch: allow_progeny=%v", gotSecret.AllowProgeny)
	}
	gotBrokerSecret, err := dst.BrokerSecret.Get(ctx, seed.brokerSecretID)
	if err != nil {
		t.Fatalf("fetch migrated broker_secret: %v", err)
	}
	if !bytes.Equal(gotBrokerSecret.SecretKey, []byte(markerBrokerSecretKey)) {
		t.Errorf("migrated broker_secret bytes did not round-trip")
	}
	gotAPIKey, err := dst.ApiKey.Get(ctx, seed.apiKeyID)
	if err != nil {
		t.Fatalf("fetch migrated api_key: %v", err)
	}
	if gotAPIKey.KeyHash != markerAPIKeyHash {
		t.Errorf("migrated api_key key_hash did not round-trip")
	}
	gotPol, err := dst.HubEncryptionPolicy.Get(ctx, 1)
	if err != nil {
		t.Fatalf("fetch migrated hub_encryption_policy: %v", err)
	}
	if len(gotPol.AllowedWriteKids) != 1 || gotPol.AllowedWriteKids[0] != "k1" {
		t.Errorf("migrated hub_encryption_policy JSON slice = %v, want [k1]", gotPol.AllowedWriteKids)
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

	// Verify RawCopy webchat_thread round-trip (including timestamp µs conversion, A3).
	dstWebchat := hub.NewWebChatStore(dstDB, "postgres")
	threads, err := dstWebchat.GetThreads(ctx, seed.user1ID.String(), seed.projectRef, 10)
	if err != nil {
		t.Fatalf("fetch migrated webchat_thread: %v", err)
	}
	if len(threads) != 1 || threads[0].AgentID != "agent-p1" || threads[0].LastMessageID != "msg-p1" {
		t.Fatalf("migrated webchat_threads = %+v", threads)
	}
	wantActivity := seed.activityTime.UTC().Truncate(time.Microsecond)
	if !threads[0].LastActivityAt.Equal(wantActivity) {
		t.Errorf("webchat_thread last_activity_at = %v, want %v", threads[0].LastActivityAt, wantActivity)
	}

	// Verify RawCopy artifact + artifact_version round-trip.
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

	// Verify typed round-trips for BOOLEAN, BIGINT, and TIMESTAMPTZ across non-Ent tables.
	var showState, showA2A, muted bool
	if err := dstDB.QueryRowContext(ctx,
		`SELECT show_state_changes, show_agent_to_agent, muted FROM webchat_thread_prefs WHERE user_id = $1 AND project_id = $2 AND agent_id = $3`,
		seed.user1ID.String(), seed.projectRef, "agent-p1",
	).Scan(&showState, &showA2A, &muted); err != nil || !showState || !showA2A || !muted {
		t.Errorf("webchat_thread_prefs booleans = (%v, %v, %v, err=%v), want (true, true, true, nil)", showState, showA2A, muted, err)
	}
	var fileSize int64
	var fileReceived bool
	if err := dstDB.QueryRowContext(ctx,
		`SELECT size, received FROM artifact_file WHERE version_id = $1 AND path = 'README.md'`,
		seed.versionID,
	).Scan(&fileSize, &fileReceived); err != nil || fileSize != 128 || !fileReceived {
		t.Errorf("artifact_file = (size=%d, received=%v, err=%v), want (128, true, nil)", fileSize, fileReceived, err)
	}

	// 4. Sequence auto-ID inserts for ALL 6 Increment columns (must get max+1).
	t.Run("Sequences_AllSixIncrementColumns", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Microsecond)

		nextPol, err := dst.HubEncryptionPolicy.Create().
			SetGeneration(2).
			SetMinReaderVersion(2).
			SetAllowedWriteKids([]string{"k2"}).
			SetRequiredReadKids([]string{"k1", "k2"}).
			SetState(hubencryptionpolicy.StatePrepared).
			SetUpdatedAt(now).
			Save(ctx)
		if err != nil {
			t.Fatalf("auto-ID hub_encryption_policy: %v", err)
		}
		if nextPol.ID != 2 {
			t.Errorf("hub_encryption_policy next ID = %d, want 2", nextPol.ID)
		}

		nextEpoch, err := dst.ConduitPrincipalEpoch.Create().
			SetPrincipalKind("agent").
			SetPrincipalID(uuid.NewString()).
			SetEpoch(1).
			Save(ctx)
		if err != nil {
			t.Fatalf("auto-ID conduit_principal_epochs: %v", err)
		}
		if nextEpoch.ID != 43 {
			t.Errorf("conduit_principal_epochs next ID = %d, want 43", nextEpoch.ID)
		}

		nextPhase, err := dst.LifecycleHookAgentPhase.Create().
			SetAgentID(uuid.NewString()).
			SetLastPhase("stopped").
			SetUpdatedAt(now).
			Save(ctx)
		if err != nil {
			t.Fatalf("auto-ID lifecycle_hook_agent_phases: %v", err)
		}
		if nextPhase.ID != 100 {
			t.Errorf("lifecycle_hook_agent_phases next ID = %d, want 100", nextPhase.ID)
		}

		nextOutbox, err := dst.AgentLifecycleOutbox.Create().
			SetEventID(uuid.NewString()).
			SetAgentID(seed.agentID).
			SetTransitionRevision(2).
			SetPayload(`{"ok":true}`).
			SetCreatedAt(now).
			SetNextAttemptAt(now).
			Save(ctx)
		if err != nil {
			t.Fatalf("auto-ID agent_lifecycle_outbox: %v", err)
		}
		if nextOutbox.ID != 11 {
			t.Errorf("agent_lifecycle_outbox next seq = %d, want 11", nextOutbox.ID)
		}

		nextDQ, err := dst.DurableQueueItem.Create().
			SetKind("test-seq").
			SetDedupKey(uuid.NewString()).
			SetProjectID(seed.projectID.String()).
			SetPayload(`{}`).
			SetNotBefore(now).
			SetCreatedAt(now).
			SetNextAttemptAt(now).
			Save(ctx)
		if err != nil {
			t.Fatalf("auto-ID durable_queue_items: %v", err)
		}
		if nextDQ.ID != 11 {
			t.Errorf("durable_queue_items next seq = %d, want 11", nextDQ.ID)
		}

		nextGH, err := dst.GithubInstallation.Create().
			SetAccountLogin("org-next").
			SetAccountType("Organization").
			SetAppID(12345).
			SetCreated(now).
			SetUpdated(now).
			Save(ctx)
		if err != nil {
			t.Fatalf("auto-ID github_installations: %v", err)
		}
		if nextGH.ID != 11 {
			t.Errorf("github_installations next installation_id = %d, want 11", nextGH.ID)
		}
	})

	// Empty-table sequence reset: migrating an empty source sets sequences with is_called=false -> first auto-ID is 1.
	t.Run("Sequences_EmptyTableStartsAtOne", func(t *testing.T) {
		emptyDir := t.TempDir()
		emptyPath := filepath.Join(emptyDir, "empty.db")
		ec, err := entc.OpenSQLite("file:"+emptyPath+"?cache=shared", entc.PoolConfig{MaxOpenConns: 1})
		if err != nil {
			t.Fatalf("open empty sqlite: %v", err)
		}
		if err := entc.AutoMigrate(ctx, ec); err != nil {
			t.Fatalf("auto-migrate empty sqlite: %v", err)
		}
		eDrv, _ := entc.SQLDriver(ec.Driver())
		if err := artifacts.NewStore(eDrv.DB(), "sqlite").Init(ctx); err != nil {
			t.Fatalf("init empty sqlite artifacts: %v", err)
		}
		if err := hub.NewWebChatStore(eDrv.DB(), "sqlite").Init(); err != nil {
			t.Fatalf("init empty sqlite webchat: %v", err)
		}
		_ = ec.Close()

		emptySrc, err := entc.OpenSQLiteReadOnly("file:" + emptyPath + "?cache=shared")
		if err != nil {
			t.Fatalf("open empty sqlite ro: %v", err)
		}
		defer func() { _ = emptySrc.Close() }()

		emptyDstDSN := newIsolatedPostgresSchema(t, baseDSN)
		emptyDst, err := entc.OpenPostgres(emptyDstDSN, entc.PoolConfig{MaxOpenConns: 5, MaxIdleConns: 2})
		if err != nil {
			t.Fatalf("open empty dst postgres: %v", err)
		}
		defer func() { _ = emptyDst.Close() }()
		if err := entc.AutoMigrate(ctx, emptyDst); err != nil {
			t.Fatalf("auto-migrate empty dst: %v", err)
		}

		if _, err := Run(ctx, emptySrc, emptyDst, Options{currentVersion: "v0.5.0"}); err != nil {
			t.Fatalf("empty Run failed: %v", err)
		}
		firstPol, err := emptyDst.HubEncryptionPolicy.Create().
			SetGeneration(1).
			SetMinReaderVersion(1).
			SetAllowedWriteKids([]string{"k1"}).
			SetRequiredReadKids([]string{"k1"}).
			SetState(hubencryptionpolicy.StateVerified).
			SetUpdatedAt(time.Now().UTC().Truncate(time.Microsecond)).
			Save(ctx)
		if err != nil {
			t.Fatalf("auto-ID on empty migrated table: %v", err)
		}
		if firstPol.ID != 1 {
			t.Errorf("first auto-ID on empty table = %d, want 1", firstPol.ID)
		}
	})

	// 5. Empty-target refusal on a second run.
	_, err = Run(ctx, src, dst, Options{currentVersion: "v0.5.0"})
	if err == nil || !strings.Contains(err.Error(), "target database already contains Hub data") {
		t.Fatalf("second run error = %v, want non-empty target refusal", err)
	}

	// 6. Mid-copy failure rollback leaves ALL target data tables with 0 rows.
	t.Run("Rollback_MidCopyLeavesAllTablesEmpty", func(t *testing.T) {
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
			currentVersion:   "v0.5.0",
			injectAfterTable: "users",
		})
		if err == nil || !strings.Contains(err.Error(), "injected test failure") {
			t.Fatalf("injected failure run error = %v, want injected error", err)
		}
		d2Drv, _ := entc.SQLDriver(dst2.Driver())
		p2, err := BuildPlan(ctx, d2Drv.DB())
		if err != nil {
			t.Fatalf("BuildPlan on rolled-back target: %v", err)
		}
		if err := checkTargetEmpty(ctx, d2Drv.DB(), p2); err != nil {
			t.Fatalf("after mid-copy rollback, target not empty: %v", err)
		}
	})

	// 7. Ledger currency and replace semantics against Postgres.
	t.Run("LedgerCurrencyAndReplace", func(t *testing.T) {
		runLedgerCase := func(t *testing.T, mutateSQL string) (*sql.DB, error) {
			t.Helper()
			caseDir := t.TempDir()
			caseSrcPath := filepath.Join(caseDir, "hub.db")
			seedAllTablesSQLiteSource(t, ctx, caseSrcPath)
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
			_, runErr := Run(ctx, roSrc, caseDst, Options{currentVersion: "v0.5.0"})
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

	// 8. Forced Postgres unique-violation on api_keys.key_hash must never leak marker value (§11 item 7).
	t.Run("SecretMarker_ForcedUniqueViolationRedacted", func(t *testing.T) {
		dupDir := t.TempDir()
		dupPath := filepath.Join(dupDir, "dup.db")
		seedDup := seedAllTablesSQLiteSource(t, ctx, dupPath)

		// Recreate api_keys without SQLite's inline UNIQUE constraint so SQLite
		// holds two rows with markerAPIKeyHash, causing Postgres to reject the
		// copy with SQLSTATE 23505 whose Detail contains
		// "Key (key_hash)=(SECRET-MARKER-APIKEY-HASH-10104) already exists."
		rw, err := entc.OpenSQLite("file:"+dupPath+"?cache=shared", entc.PoolConfig{MaxOpenConns: 1})
		if err != nil {
			t.Fatalf("open dup sqlite rw: %v", err)
		}
		rwDrv, _ := entc.SQLDriver(rw.Driver())
		var origDDL string
		if err := rwDrv.DB().QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='table' AND name='api_keys'`).Scan(&origDDL); err != nil {
			_ = rw.Close()
			t.Fatalf("read api_keys DDL: %v", err)
		}
		noUniqDDL := strings.ReplaceAll(origDDL, "UNIQUE", "")
		noUniqDDL = strings.Replace(noUniqDDL, "`api_keys`", "`api_keys_nouniq`", 1)
		noUniqDDL = strings.Replace(noUniqDDL, `"api_keys"`, `"api_keys_nouniq"`, 1)
		for _, stmt := range []string{
			noUniqDDL,
			`INSERT INTO api_keys_nouniq SELECT * FROM api_keys`,
			`DROP TABLE api_keys`,
			`ALTER TABLE api_keys_nouniq RENAME TO api_keys`,
		} {
			if _, err := rwDrv.DB().ExecContext(ctx, stmt); err != nil {
				_ = rw.Close()
				t.Fatalf("recreate sqlite api_keys without unique (%s): %v", stmt, err)
			}
		}
		if err := rw.ApiKey.Create().
			SetID(uuid.New()).
			SetUserID(seedDup.user2ID).
			SetName("dup-key").
			SetPrefix("scion_dup").
			SetKeyHash(markerAPIKeyHash).
			SetScopes("read").
			SetCreated(time.Now().UTC().Truncate(time.Second)).
			Exec(ctx); err != nil {
			_ = rw.Close()
			t.Fatalf("insert duplicate api_key on sqlite: %v", err)
		}
		_ = rw.Close()

		roSrc, err := entc.OpenSQLiteReadOnly("file:" + dupPath + "?cache=shared")
		if err != nil {
			t.Fatalf("open dup sqlite ro: %v", err)
		}
		defer func() { _ = roSrc.Close() }()

		dupDstDSN := newIsolatedPostgresSchema(t, baseDSN)
		dupDst, err := entc.OpenPostgres(dupDstDSN, entc.PoolConfig{MaxOpenConns: 5, MaxIdleConns: 2})
		if err != nil {
			t.Fatalf("open dup postgres: %v", err)
		}
		defer func() { _ = dupDst.Close() }()
		if err := entc.AutoMigrate(ctx, dupDst); err != nil {
			t.Fatalf("auto-migrate dup postgres: %v", err)
		}

		var errLogs bytes.Buffer
		_, runErr := Run(ctx, roSrc, dupDst, Options{
			currentVersion: "v0.5.0",
			Logf: func(format string, args ...any) {
				errLogs.WriteString(fmt.Sprintf(format, args...) + "\n")
			},
		})
		if runErr == nil {
			t.Fatal("expected unique-violation error on duplicate api_keys.key_hash, got nil")
		}
		combined := runErr.Error() + "\n" + errLogs.String()
		if strings.Contains(combined, markerAPIKeyHash) {
			t.Fatalf("forced unique-violation error leaked api_keys.key_hash marker: %s", combined)
		}
		if !strings.Contains(runErr.Error(), "23505") {
			t.Errorf("expected SQLSTATE 23505 in redacted error, got: %v", runErr)
		}
		var pgErr *pgconn.PgError
		if !errors.As(runErr, &pgErr) {
			t.Errorf("expected errors.As(*pgconn.PgError) to succeed on redacted error: %v", runErr)
		} else if pgErr.Detail != "" || pgErr.Where != "" {
			t.Errorf("redacted *pgconn.PgError retained Detail=%q Where=%q", pgErr.Detail, pgErr.Where)
		}
	})

	// 9. Liveness preflight against Postgres: live heartbeat refused, --source-running-ok succeeds.
	t.Run("Preflight_LiveSourceHubRefusedUnlessOverride", func(t *testing.T) {
		liveDir := t.TempDir()
		livePath := filepath.Join(liveDir, "live.db")
		seedAllTablesSQLiteSource(t, ctx, livePath)

		now := time.Now().UTC().Truncate(time.Second)
		rw, err := entc.OpenSQLite("file:"+livePath+"?cache=shared", entc.PoolConfig{MaxOpenConns: 1})
		if err != nil {
			t.Fatalf("open live sqlite rw: %v", err)
		}
		if err := rw.HubInstance.Create().
			SetID("live-hub-1").
			SetLabel("workstation-live").
			SetVersion("v0.5.0").
			SetStartedAt(now.Add(-time.Minute)).
			SetLastSeen(now.Add(-5 * time.Second)).
			Exec(ctx); err != nil {
			_ = rw.Close()
			t.Fatalf("seed live hub_instance: %v", err)
		}
		_ = rw.Close()

		roSrc, err := entc.OpenSQLiteReadOnly("file:" + livePath + "?cache=shared")
		if err != nil {
			t.Fatalf("open live sqlite ro: %v", err)
		}
		defer func() { _ = roSrc.Close() }()

		liveDstDSN := newIsolatedPostgresSchema(t, baseDSN)
		liveDst, err := entc.OpenPostgres(liveDstDSN, entc.PoolConfig{MaxOpenConns: 5, MaxIdleConns: 2})
		if err != nil {
			t.Fatalf("open live postgres: %v", err)
		}
		defer func() { _ = liveDst.Close() }()
		if err := entc.AutoMigrate(ctx, liveDst); err != nil {
			t.Fatalf("auto-migrate live postgres: %v", err)
		}

		// Refused without override.
		_, err = Run(ctx, roSrc, liveDst, Options{currentVersion: "v0.5.0"})
		if err == nil || !strings.Contains(err.Error(), "source Hub appears to be running") || !strings.Contains(err.Error(), "workstation-live") {
			t.Fatalf("expected live hub refusal, got: %v", err)
		}

		// Allowed with --source-running-ok.
		rep, err := Run(ctx, roSrc, liveDst, Options{
			currentVersion:  "v0.5.0",
			SourceRunningOK: true,
		})
		if err != nil || !rep.Committed {
			t.Fatalf("expected --source-running-ok to succeed, got rep=%v err=%v", rep, err)
		}
	})

	// 10. Unclassified source table refused without IgnoreSourceTables and allowed with it.
	t.Run("IgnoreSourceTable_RefusedWithoutFlagAllowedWithFlag", func(t *testing.T) {
		extraDir := t.TempDir()
		extraPath := filepath.Join(extraDir, "extra.db")
		seedAllTablesSQLiteSource(t, ctx, extraPath)

		rw, err := entc.OpenSQLite("file:"+extraPath+"?cache=shared", entc.PoolConfig{MaxOpenConns: 1})
		if err != nil {
			t.Fatalf("open extra sqlite rw: %v", err)
		}
		rwDrv, _ := entc.SQLDriver(rw.Driver())
		if _, err := rwDrv.DB().ExecContext(ctx, `CREATE TABLE legacy_unclassified_tbl (id TEXT PRIMARY KEY)`); err != nil {
			_ = rw.Close()
			t.Fatalf("create unclassified table: %v", err)
		}
		_ = rw.Close()

		roSrc, err := entc.OpenSQLiteReadOnly("file:" + extraPath + "?cache=shared")
		if err != nil {
			t.Fatalf("open extra sqlite ro: %v", err)
		}
		defer func() { _ = roSrc.Close() }()

		extraDstDSN := newIsolatedPostgresSchema(t, baseDSN)
		extraDst, err := entc.OpenPostgres(extraDstDSN, entc.PoolConfig{MaxOpenConns: 5, MaxIdleConns: 2})
		if err != nil {
			t.Fatalf("open extra postgres: %v", err)
		}
		defer func() { _ = extraDst.Close() }()
		if err := entc.AutoMigrate(ctx, extraDst); err != nil {
			t.Fatalf("auto-migrate extra postgres: %v", err)
		}

		// Refused without --ignore-source-table.
		_, err = Run(ctx, roSrc, extraDst, Options{currentVersion: "v0.5.0"})
		if err == nil || !strings.Contains(err.Error(), "legacy_unclassified_tbl") || !strings.Contains(err.Error(), "--ignore-source-table") {
			t.Fatalf("expected unclassified-table refusal naming legacy_unclassified_tbl, got: %v", err)
		}

		// Succeeds when acknowledged via IgnoreSourceTables.
		rep, err := Run(ctx, roSrc, extraDst, Options{
			currentVersion:     "v0.5.0",
			IgnoreSourceTables: []string{"legacy_unclassified_tbl"},
		})
		if err != nil || !rep.Committed {
			t.Fatalf("expected migration with IgnoreSourceTables to succeed, got rep=%v err=%v", rep, err)
		}
	})
}

type allTablesSeed struct {
	user1ID           uuid.UUID
	user2ID           uuid.UUID
	projectID         uuid.UUID
	agentID           uuid.UUID
	parentGroupID     uuid.UUID
	childGroupID      uuid.UUID
	secretID          uuid.UUID
	brokerSecretID    uuid.UUID
	apiKeyID          uuid.UUID
	sessionMetricsIDs [2]uuid.UUID
	segmentStarts     [2]time.Time
	subMicroResendID  uuid.UUID
	projectRef        string
	artifactID        string
	versionID         string
	activityTime      time.Time
	artifactTime      time.Time
}

func seedAllTablesSQLiteSource(t *testing.T, ctx context.Context, path string) allTablesSeed {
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
	seed := allTablesSeed{
		user1ID:           uuid.New(),
		user2ID:           uuid.New(),
		projectID:         uuid.New(),
		agentID:           uuid.New(),
		parentGroupID:     uuid.New(),
		childGroupID:      uuid.New(),
		secretID:          uuid.New(),
		brokerSecretID:    uuid.New(),
		apiKeyID:          uuid.New(),
		sessionMetricsIDs: [2]uuid.UUID{uuid.New(), uuid.New()},
		segmentStarts:     [2]time.Time{segStart, segStart.Add(30 * time.Minute)},
		subMicroResendID:  uuid.New(),
		projectRef:        uuid.New().String(),
		artifactID:        uuid.New().String(),
		versionID:         uuid.New().String(),
		activityTime:      time.Date(2026, 6, 15, 11, 22, 33, 456789123, cest),
		artifactTime:      time.Date(2026, 6, 15, 12, 34, 56, 789123456, cest),
	}

	// Track seeded PKs so the reflective seeder satisfies all FK references cleanly.
	seededPKs := make(map[string]any, len(ent.EntityTables))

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
	seededPKs["users"] = seed.user1ID

	if err := c.Project.Create().
		SetID(seed.projectID).SetName("Demo").SetSlug("demo").
		SetOwnerID(seed.user1ID.String()).SetCreated(now).SetUpdated(now).
		Exec(ctx); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	seededPKs["projects"] = seed.projectID

	if err := c.Agent.Create().
		SetID(seed.agentID).SetSlug("agent-p2").SetName("Agent Phase 2").
		SetProjectID(seed.projectID).SetStatus(agent.StatusRunning).
		SetCreatedBy(seed.user1ID).SetOwnerID(seed.user2ID).SetCreated(now).SetUpdated(now).
		Exec(ctx); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	seededPKs["agents"] = seed.agentID

	// Sensitive tables with secret markers for output/error redaction scan.
	if err := c.Secret.Create().
		SetID(seed.secretID).SetKey("TEST_SECRET").SetEncryptedValue(markerSecretCiphertext).
		SetSecretType(secret.SecretTypeEnvironment).SetScope("project").SetScopeID(seed.projectID.String()).
		SetAllowProgeny(true).SetCreated(now).SetUpdated(now).
		Exec(ctx); err != nil {
		t.Fatalf("seed secret: %v", err)
	}
	seededPKs["secrets"] = seed.secretID

	if err := c.BrokerSecret.Create().
		SetID(seed.brokerSecretID).SetSecretKey([]byte(markerBrokerSecretKey)).
		SetAlgorithm("hmac-sha256").SetStatus("active").SetCreated(now).
		Exec(ctx); err != nil {
		t.Fatalf("seed broker_secret: %v", err)
	}
	seededPKs["broker_secrets"] = seed.brokerSecretID

	if err := c.ApiKey.Create().
		SetID(seed.apiKeyID).SetUserID(seed.user1ID).SetName("primary").
		SetPrefix("scion_test").SetKeyHash(markerAPIKeyHash).SetScopes("read").
		SetCreated(now).
		Exec(ctx); err != nil {
		t.Fatalf("seed api_key: %v", err)
	}
	seededPKs["api_keys"] = seed.apiKeyID

	// Stopped HubInstance with older release version so liveness & version preflights pass.
	if err := c.HubInstance.Create().
		SetID("hub-stopped-1").SetLabel("hub-stopped").SetVersion("v0.4.0").
		SetStartedAt(now.Add(-time.Hour)).SetLastSeen(now.Add(-5 * time.Minute)).SetStoppedAt(now.Add(-5 * time.Minute)).
		Exec(ctx); err != nil {
		t.Fatalf("seed hub_instance: %v", err)
	}
	seededPKs["hub_instances"] = "hub-stopped-1"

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
	seededPKs["agent_session_metrics"] = seed.sessionMetricsIDs[0]

	// Explicit-ID seeds for Increment tables with known max values.
	if err := c.HubEncryptionPolicy.Create().
		SetID(1).SetGeneration(1).SetMinReaderVersion(2).
		SetAllowedWriteKids([]string{"k1"}).SetRequiredReadKids([]string{"k1"}).
		SetState(hubencryptionpolicy.StateVerified).SetUpdatedAt(now).
		Exec(ctx); err != nil {
		t.Fatalf("seed hub_encryption_policy: %v", err)
	}
	seededPKs["hub_encryption_policy"] = 1

	if err := c.ConduitPrincipalEpoch.Create().
		SetID(42).SetPrincipalKind("agent").SetPrincipalID(seed.agentID.String()).SetEpoch(7).
		Exec(ctx); err != nil {
		t.Fatalf("seed conduit_principal_epoch: %v", err)
	}
	seededPKs["conduit_principal_epochs"] = 42

	if err := c.LifecycleHookAgentPhase.Create().
		SetID(99).SetAgentID(seed.agentID.String()).SetLastPhase("running").SetUpdatedAt(now).
		Exec(ctx); err != nil {
		t.Fatalf("seed lifecycle_hook_agent_phase: %v", err)
	}
	seededPKs["lifecycle_hook_agent_phases"] = 99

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
	seededPKs["groups"] = seed.parentGroupID

	// Reflectively seed all remaining Ent tables (bringing coverage to 129/129).
	seedAllRemainingEntTables(t, ctx, c, seededPKs, now)

	// Non-Ent webchat_* tables (all 14, including webchat_migrations populated by Init()).
	if err := wcStore.TouchThread(ctx, seed.user1ID.String(), seed.projectRef, "agent-p1", "msg-p1", seed.activityTime); err != nil {
		t.Fatalf("seed webchat_thread: %v", err)
	}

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
		{
			"webchat_message_reaction",
			`INSERT INTO webchat_message_reaction (message_id, emoji, actor_kind, actor_id, actor_ref, conversation_key, conversation_id, project_id, reacted_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{"msg-p1", "👍", "user", seed.user1ID.String(), "user:alice@example.com", "topic:topic-p3", "conv-p3", seed.projectRef, tsRFC},
		},
		{
			"webchat_message_reaction_rev",
			`INSERT INTO webchat_message_reaction_rev (message_id, rev) VALUES (?, ?)`,
			[]any{"msg-p1", 1},
		},
		{
			"webchat_message_recipient",
			`INSERT INTO webchat_message_recipient (message_id, agent_id, via) VALUES (?, ?, ?)`,
			[]any{"msg-p1", seed.agentID.String(), "explicit"},
		},
		{
			"webchat_reaction_event",
			`INSERT INTO webchat_reaction_event (message_id, event_id, target_message_id, emoji, op, actor_kind, actor_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			[]any{"msg-rx-1", "evt-rx-1", "msg-p1", "👍", "add", "user", seed.user1ID.String()},
		},
	}
	for _, s := range webchatSeeds {
		if _, err := db.ExecContext(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed %s: %v", s.name, err)
		}
	}

	// Non-Ent artifact* tables (all 12, including artifact_migrations populated by Init()).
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
			[]any{markerRedemptionNonce, tsArt},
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
		{
			"artifact_html_thread",
			`INSERT INTO artifact_html_thread (id, artifact_id, original_seq, anchor_json, state, rev, last_activity_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{"html-thread-p1", seed.artifactID, 1, `{"kind":"element","file":"index.html","tag":"hero"}`, "open", 1, tsArt, tsArt},
		},
		{
			"artifact_html_comment",
			`INSERT INTO artifact_html_comment (id, artifact_id, thread_id, author_kind, author_ref, started_seq, viewed_seq, ordinal, body, composed_at, posted_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{"html-comment-p1", seed.artifactID, "html-thread-p1", "user", seed.user2ID.String(), 1, 1, 1, "looks good", tsArt, tsArt},
		},
		{
			"artifact_html_mention",
			`INSERT INTO artifact_html_mention (comment_id, artifact_id, target_kind, target_ref, start_offset, end_offset) VALUES (?, ?, ?, ?, ?, ?)`,
			[]any{"html-comment-p1", seed.artifactID, "user", seed.user1ID.String(), 0, 5},
		},
		{
			"artifact_html_pending",
			`INSERT INTO artifact_html_pending (id, artifact_id, author_kind, author_ref, started_seq, initial_anchor_json, viewed_seq, rev, body, mentions_json, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{"html-pending-p1", seed.artifactID, "user", seed.user2ID.String(), 1, `{"kind":"element","file":"index.html","tag":"hero"}`, 1, 1, "draft note", `[]`, tsArt, tsArt},
		},
		{
			"artifact_html_presence",
			`INSERT INTO artifact_html_presence (artifact_id, principal_kind, principal_ref, tab_id, viewed_seq, expires_at) VALUES (?, ?, ?, ?, ?, ?)`,
			[]any{seed.artifactID, "user", seed.user2ID.String(), "tab-p1", 1, tsArt},
		},
		{
			"artifact_html_change",
			`INSERT INTO artifact_html_change (artifact_id, revision, updated_at) VALUES (?, ?, ?)`,
			[]any{seed.artifactID, 1, tsArt},
		},
		{
			"artifact_html_operation",
			`INSERT INTO artifact_html_operation (artifact_id, actor_kind, actor_ref, operation_id, request_digest, result_json, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			[]any{seed.artifactID, "user", seed.user2ID.String(), "op-p1", "digest-p1", `{}`, tsArt},
		},
		{
			"artifact_html_notice",
			`INSERT INTO artifact_html_notice (delivery_id, operation_id, artifact_id, actor_kind, actor_ref, recipient_kind, recipient_ref, comment_ids_json, viewed_seq, state, attempt_count, next_attempt_at, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{"html-notice-p1", "op-p1", seed.artifactID, "user", seed.user2ID.String(), "user", seed.user1ID.String(), `["html-comment-p1"]`, 1, "pending", 0, tsArt, tsArt, tsArt},
		},
		{
			"artifact_app_versions",
			`INSERT INTO artifact_app_versions (version_id, artifact_id, seq, project_id, owner_agent_id, manifest_digest, contract_json, enabled_at, disabled_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{seed.versionID, seed.artifactID, 1, seed.projectRef, seed.agentID.String(), strings.Repeat("b", 64), `{"version":1,"actions":[]}`, tsArt, nil},
		},
		{
			"artifact_app_requests",
			`INSERT INTO artifact_app_requests (id, version_id, artifact_id, viewer_id, target_agent_id, authority_snapshot, operation_id, intent_digest, action, input_json, state, revision, delivery_id, attempt_count, next_attempt_at, created_at, deadline) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{"app-req-p1", seed.versionID, seed.artifactID, seed.user2ID.String(), seed.agentID.String(), "viewer", "app-op-p1", strings.Repeat("c", 64), "submit", `{}`, "queued", 1, "app-deliv-p1", 0, tsArt, tsArt, tsArt},
		},
		{
			"artifact_app_handlers",
			`INSERT INTO artifact_app_handlers (artifact_id, action, owner_agent_id, project_id, argv_json, argv_digest, workdir, timeout_s, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{seed.artifactID, "submit", seed.agentID.String(), seed.projectRef, `["/home/scion/handler.sh"]`, strings.Repeat("d", 64), "~", 30, tsArt},
		},
		{
			"artifact_app_state",
			`INSERT INTO artifact_app_state (artifact_id, scope_key, state_json, revision, updated_at) VALUES (?, ?, ?, ?, ?)`,
			[]any{seed.artifactID, "", `{"done":true}`, 1, tsArt},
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

	schema := "srv_mig_all_" + strings.ReplaceAll(uuid.NewString(), "-", "")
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
