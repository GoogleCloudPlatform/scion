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

//go:build !no_sqlite && unix

package e2e

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/trajectorysegment"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/runtimebroker/harvest"
	scionhub "github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/shipper"
)

func TestVerticalSlice_SnapshotShipReassembleAndDedupe(t *testing.T) {
	env := setupE2EForHarness(t, true, "antigravity")
	ctx := context.Background()

	rel := ".gemini/antigravity-cli/conversations/11111111-2222-4333-8444-555555555551.db"
	dbPath := filepath.Join(env.homeDir, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))

	client := scionhub.NewClientWithConfig(env.httpSrv.URL, env.token, env.agent.ID)
	uploader := scionhub.NewTrajectoryUploader(client)

	now := time.Date(2026, 11, 28, 23, 0, 0, 0, time.UTC)
	s, err := shipper.New(shipper.Config{
		HomeDir:         env.homeDir,
		RunID:           env.runID,
		Harness:         "antigravity",
		MaxSegmentBytes: 4096, // force multi-segment generation
		MaxRoundBytes:   1 << 20,
		Uploader:        uploader,
		Now:             func() time.Time { return now },
	})
	require.NoError(t, err)
	_, err = s.Baseline(ctx)
	require.NoError(t, err)

	// Build a real SQLite DB in WAL mode with enough rows for multiple segments.
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	_, err = db.Exec(`PRAGMA journal_mode=WAL;`)
	require.NoError(t, err)
	initPinnedAntigravitySchema(t, db)
	for i := 0; i < 40; i++ {
		_, err = db.Exec(`INSERT INTO steps(idx, step_payload) VALUES (?, ?);`, i, strings.Repeat("e2e-snap-row-", 20))
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())

	// 1. Ship generation 0 snapshot.
	r1, err := s.RunRound(ctx, shipper.RoundOptions{Reason: shipper.ReasonPeriodic})
	require.NoError(t, err)
	require.Empty(t, r1.ArtifactErrors)
	require.Greater(t, r1.SegmentsShipped, 1, "expected multi-segment snapshot")

	rows, err := env.entClient.TrajectorySegment.Query().
		Where(
			trajectorysegment.AgentIDEQ(env.agent.ID),
			trajectorysegment.RunIDEQ(env.runID),
		).
		All(ctx)
	require.NoError(t, err)
	require.Len(t, rows, r1.SegmentsShipped)

	// Verify manifests alone declare artifact_size, artifact_sha256, artifact_kind, snapshot_method.
	var gen0Size int64
	var gen0SHA string
	for _, r := range rows {
		require.Equal(t, telemetrycontract.TrajectoryArtifactKindSnapshot, r.ArtifactKind)
		require.NotNil(t, r.ArtifactSize)
		require.NotNil(t, r.ArtifactSha256)
		require.NotNil(t, r.SnapshotMethod)
		assert.Equal(t, telemetrycontract.TrajectorySnapshotMethodVacuumInto, *r.SnapshotMethod)

		mrc, _, derr := env.storage.Download(ctx, r.ManifestPath)
		require.NoError(t, derr)
		mBytes, rerr := io.ReadAll(mrc)
		require.NoError(t, mrc.Close())
		require.NoError(t, rerr)
		var m telemetrycontract.TrajectorySegmentManifest
		require.NoError(t, json.Unmarshal(mBytes, &m))
		assert.Equal(t, telemetrycontract.TrajectoryManifestSchemaVersion, m.SchemaVersion)
		assert.Equal(t, telemetrycontract.TrajectoryArtifactKindSnapshot, m.ArtifactKind)
		assert.Equal(t, telemetrycontract.TrajectorySnapshotMethodVacuumInto, m.SnapshotMethod)
		require.NotNil(t, m.ArtifactSize)
		assert.Equal(t, *r.ArtifactSize, *m.ArtifactSize)
		assert.Equal(t, *r.ArtifactSha256, m.ArtifactSHA256)
		assert.False(t, m.IncompleteTail)
		gen0Size = *m.ArtifactSize
		gen0SHA = m.ArtifactSHA256
	}

	// Reassemble generation 0, verify byte-identical SHA-256 and open in SQLite.
	gen0Bytes := reassembleGeneration(t, ctx, env.storage, rows, 0)
	require.Equal(t, gen0Size, int64(len(gen0Bytes)))
	sum0 := sha256.Sum256(gen0Bytes)
	require.Equal(t, gen0SHA, hex.EncodeToString(sum0[:]))

	re0Path := filepath.Join(t.TempDir(), "gen0.db")
	require.NoError(t, os.WriteFile(re0Path, gen0Bytes, 0o600))
	re0DB, err := sql.Open("sqlite", re0Path)
	require.NoError(t, err)
	var cnt0 int
	require.NoError(t, re0DB.QueryRow(`SELECT COUNT(*) FROM steps`).Scan(&cnt0))
	require.NoError(t, re0DB.Close())
	assert.Equal(t, 40, cnt0)

	// 2. Unchanged DB ships nothing on a subsequent round.
	now = now.Add(10 * time.Minute)
	r2, err := s.RunRound(ctx, shipper.RoundOptions{Reason: shipper.ReasonPeriodic})
	require.NoError(t, err)
	assert.Equal(t, 0, r2.SegmentsShipped)

	// 3. Modify DB and ship generation 1 on session_end.
	db2, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	_, err = db2.Exec(`INSERT INTO steps(idx, step_payload) VALUES (?, ?);`, 40, "row-41-after-change")
	require.NoError(t, err)
	require.NoError(t, db2.Close())

	r3, err := s.RunRound(ctx, shipper.RoundOptions{Reason: shipper.ReasonSessionEnd})
	require.NoError(t, err)
	require.Empty(t, r3.ArtifactErrors)
	require.Greater(t, r3.SegmentsShipped, 0)

	rows2, err := env.entClient.TrajectorySegment.Query().
		Where(
			trajectorysegment.AgentIDEQ(env.agent.ID),
			trajectorysegment.RunIDEQ(env.runID),
		).
		All(ctx)
	require.NoError(t, err)

	gen1Bytes := reassembleGeneration(t, ctx, env.storage, rows2, 1)
	re1Path := filepath.Join(t.TempDir(), "gen1.db")
	require.NoError(t, os.WriteFile(re1Path, gen1Bytes, 0o600))
	re1DB, err := sql.Open("sqlite", re1Path)
	require.NoError(t, err)
	var cnt1 int
	require.NoError(t, re1DB.QueryRow(`SELECT COUNT(*) FROM steps`).Scan(&cnt1))
	require.NoError(t, re1DB.Close())
	assert.Equal(t, 41, cnt1)
}

func TestBrokerHarvest_RawCopyTarSnapshot_EndToEnd(t *testing.T) {
	ctx := context.Background()

	// 1. Real Hub with trajectory capture enabled + local storage.
	entClient := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(entClient)

	cur := experiments.Default()
	var active []experiments.Experiment
	for _, e := range cur.All() {
		if e.Name == experiments.TokenomicsTrajectoryCapture {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, cur.Retired())
	require.NoError(t, err)

	srv, err := hub.New(hub.ServerConfig{
		HubID:               "hub-e2e-snap-s4",
		DevAuthToken:        "e2e-dev-token",
		SharedSigningSecret: "test-e2e-snap-s4-secret-32bytes!",
		BrokerAuthConfig:    hub.DefaultBrokerAuthConfig(),
		Experiments:         reg,
	}, st)
	require.NoError(t, err)

	loc, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "local",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	srv.SetStorage(loc)

	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	brokerID := api.NewUUID()
	brokerKey := []byte("test-broker-snap-s4-hmac-key-012345")
	require.NoError(t, st.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:   brokerID,
		Name: "e2e-snap-s4-broker",
		Slug: "e2e-snap-s4-broker",
	}))
	require.NoError(t, st.CreateBrokerSecret(ctx, &store.BrokerSecret{
		BrokerID:  brokerID,
		SecretKey: brokerKey,
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
		CreatedAt: time.Now().UTC(),
		Status:    store.BrokerSecretStatusActive,
	}))

	proj := &store.Project{
		ID:   api.NewUUID(),
		Name: "e2e-snap-s4-proj",
		Slug: "e2e-snap-s4-proj",
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	runID := "run-" + api.NewUUID()
	ag := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "e2e-snap-s4-agent",
		Name:            "e2e-snap-s4-agent",
		ProjectID:       proj.ID,
		RuntimeBrokerID: brokerID,
		RunID:           runID,
		OwnerID:         hub.DevUserID,
		CreatedBy:       hub.DevUserID,
		AppliedConfig: &store.AgentAppliedConfig{
			Harness:       "antigravity",
			HarnessConfig: "antigravity-default",
		},
		Template: "developer",
	}
	require.NoError(t, st.CreateAgent(ctx, ag))

	hubID := srv.HubID()
	_, err = st.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:         runID,
		HubID:         hubID,
		ProjectID:     proj.ID,
		AgentID:       ag.ID,
		AgentSlug:     ag.Slug,
		Harness:       "antigravity",
		HarnessConfig: "antigravity-default",
		Template:      "developer",
	})
	require.NoError(t, err)

	agentTok, cred, err := srv.GetAgentTokenService().SignAgentToken(hub.AgentTokenGrant{
		AgentID:   ag.ID,
		ProjectID: proj.ID,
		Scopes:    []hub.AgentTokenScope{hub.ScopeAgentStatusUpdate},
	}, runID)
	require.NoError(t, err)
	require.NoError(t, st.CreateAgentCredential(ctx, cred))

	// 2. In-container shipper baselines empty home, then antigravity creates its
	//    unfiltered SQLite DB in WAL mode and ships gen 0 via vacuum_into.
	homeDir := t.TempDir()
	rel := ".gemini/antigravity-cli/conversations/11111111-2222-4333-8444-555555555552.db"
	dbPath := filepath.Join(homeDir, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))

	agentClient := scionhub.NewClientWithConfig(httpSrv.URL, agentTok, ag.ID)
	inContainerShipper, err := shipper.New(shipper.Config{
		HomeDir:     homeDir,
		RunID:       runID,
		Harness:     "antigravity",
		OriginHubID: hubID,
		Uploader:    scionhub.NewTrajectoryUploader(agentClient),
	})
	require.NoError(t, err)
	_, err = inContainerShipper.Baseline(ctx)
	require.NoError(t, err)

	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	_, err = db.Exec(`PRAGMA journal_mode=WAL;`)
	require.NoError(t, err)
	initPinnedAntigravitySchema(t, db)
	_, err = db.Exec(`INSERT INTO steps(idx, step_payload) VALUES (0, 'pre-crash-row');`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	r0, err := inContainerShipper.RunRound(ctx, shipper.RoundOptions{Reason: shipper.ReasonPeriodic})
	require.NoError(t, err)
	require.Empty(t, r0.ArtifactErrors)
	require.Greater(t, r0.SegmentsShipped, 0)

	// 3. Post-snapshot writes into WAL without checkpointing (simulating a
	//    container crash leaving uncheckpointed frames in conv-s4.db-wal).
	//    Hold a quiescent read transaction on a second handle so SQLite does
	//    not auto-checkpoint and remove -wal when the writer closes.
	pinDB, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pinDB.Close() })
	pinTx, err := pinDB.Begin()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pinTx.Rollback() })
	var pinCnt int
	require.NoError(t, pinTx.QueryRow(`SELECT COUNT(*) FROM steps`).Scan(&pinCnt))
	require.Equal(t, 1, pinCnt)

	writerDB, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	_, err = writerDB.Exec(`PRAGMA wal_autocheckpoint=0;`)
	require.NoError(t, err)
	_, err = writerDB.Exec(`INSERT INTO steps(idx, step_payload) VALUES (1, 'post-crash-wal-row');`)
	require.NoError(t, err)
	require.NoError(t, writerDB.Close())

	walStat, err := os.Stat(dbPath + "-wal")
	require.NoError(t, err, "expected uncheckpointed -wal file on disk")
	require.Greater(t, walStat.Size(), int64(0))

	// 4. Container is now stopped ("dead"); broker runs pre_delete harvest.
	hc, err := hubclient.New(httpSrv.URL, hubclient.WithHMACAuth(brokerID, brokerKey))
	require.NoError(t, err)
	bhc, ok := hc.(hubclient.BrokerHarvestClient)
	require.True(t, ok)

	eng := harvest.New(harvest.Config{
		Hub:   harvest.NewHubClientAdapter(bhc, brokerID),
		HubID: hubID,
	})
	rep := eng.Harvest(ctx, harvest.Target{
		AgentID:      ag.ID,
		Slug:         ag.Slug,
		ProjectID:    proj.ID,
		RunID:        runID,
		Harness:      "antigravity",
		HomeDir:      homeDir,
		RuntimeName:  "docker",
		HomeReadable: true,
	}, harvest.TriggerPreDelete)

	require.Equal(t, harvest.OutcomeComplete, rep.Outcome, "report=%+v", rep)
	require.Equal(t, harvest.TrajectoryShipped, rep.Trajectory)
	require.Greater(t, rep.SegmentsCommitted, 0)

	// 5. Verify gen 1 committed with snapshot_method="raw_copy_tar" and complete manifests.
	rows, err := envQueryTrajectorySegments(ctx, entClient, ag.ID, runID)
	require.NoError(t, err)

	var gen1Rows []*ent.TrajectorySegment
	var gen1Size int64
	var gen1SHA string
	for _, r := range rows {
		if r.Generation != 1 {
			continue
		}
		gen1Rows = append(gen1Rows, r)
		require.Equal(t, telemetrycontract.TrajectoryArtifactKindSnapshot, r.ArtifactKind)
		require.NotNil(t, r.SnapshotMethod)
		assert.Equal(t, telemetrycontract.TrajectorySnapshotMethodRawCopyTar, *r.SnapshotMethod)
		require.NotNil(t, r.ArtifactSize)
		require.NotNil(t, r.ArtifactSha256)

		mrc, _, derr := loc.Download(ctx, r.ManifestPath)
		require.NoError(t, derr)
		mBytes, rerr := io.ReadAll(mrc)
		require.NoError(t, mrc.Close())
		require.NoError(t, rerr)
		var m telemetrycontract.TrajectorySegmentManifest
		require.NoError(t, json.Unmarshal(mBytes, &m))
		assert.Equal(t, telemetrycontract.TrajectoryArtifactKindSnapshot, m.ArtifactKind)
		assert.Equal(t, telemetrycontract.TrajectorySnapshotMethodRawCopyTar, m.SnapshotMethod)
		require.NotNil(t, m.ArtifactSize)
		assert.Equal(t, *r.ArtifactSize, *m.ArtifactSize)
		assert.Equal(t, *r.ArtifactSha256, m.ArtifactSHA256)
		assert.False(t, m.IncompleteTail)
		gen1Size = *m.ArtifactSize
		gen1SHA = m.ArtifactSHA256
	}
	require.NotEmpty(t, gen1Rows, "expected gen 1 raw_copy_tar segments")

	// 6. Reassemble gen 1 tar, verify SHA-256 and exact members ("db", "wal"),
	//    extract to a fresh directory, open in SQLite, verify PRAGMA integrity_check
	//    and confirm both pre-crash and post-crash WAL rows are present.
	tarBytes := reassembleGeneration(t, ctx, loc, rows, 1)
	require.Equal(t, gen1Size, int64(len(tarBytes)))
	sum1 := sha256.Sum256(tarBytes)
	require.Equal(t, gen1SHA, hex.EncodeToString(sum1[:]))

	extractDir := t.TempDir()
	tr := tar.NewReader(bytes.NewReader(tarBytes))
	var memberNames []string
	for {
		hdr, terr := tr.Next()
		if terr == io.EOF {
			break
		}
		require.NoError(t, terr)
		memberNames = append(memberNames, hdr.Name)
		content, rerr := io.ReadAll(tr)
		require.NoError(t, rerr)
		switch hdr.Name {
		case "db":
			require.NoError(t, os.WriteFile(filepath.Join(extractDir, "recovered.db"), content, 0o600))
		case "wal":
			require.NoError(t, os.WriteFile(filepath.Join(extractDir, "recovered.db-wal"), content, 0o600))
		default:
			t.Fatalf("unexpected tar member %q", hdr.Name)
		}
	}
	require.Equal(t, []string{"db", "wal"}, memberNames)

	recDB, err := sql.Open("sqlite", filepath.Join(extractDir, "recovered.db"))
	require.NoError(t, err)
	defer func() { _ = recDB.Close() }()

	var integrity string
	require.NoError(t, recDB.QueryRow(`PRAGMA integrity_check;`).Scan(&integrity))
	assert.Equal(t, "ok", integrity)

	qRows, err := recDB.Query(`SELECT step_payload FROM steps ORDER BY idx;`)
	require.NoError(t, err)
	var bodies []string
	for qRows.Next() {
		var body string
		require.NoError(t, qRows.Scan(&body))
		bodies = append(bodies, body)
	}
	require.NoError(t, qRows.Close())
	require.NoError(t, qRows.Err())
	assert.Equal(t, []string{"pre-crash-row", "post-crash-wal-row"}, bodies)
}

// TestBrokerHarvest_FilteredSnapshotSkipped_EndToEnd verifies that table-filtered
// SQLite snapshot rules (opencode) ship in-container via allowlist_copy with zero
// credential leakage and are skipped fail-closed by host broker HarvestMode so
// raw_copy_tar can never exfiltrate uncheckpointed credential WAL frames.
func TestBrokerHarvest_FilteredSnapshotSkipped_EndToEnd(t *testing.T) {
	ctx := context.Background()

	// 1. Real Hub with trajectory capture enabled + local storage.
	entClient := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(entClient)

	cur := experiments.Default()
	var active []experiments.Experiment
	for _, e := range cur.All() {
		if e.Name == experiments.TokenomicsTrajectoryCapture {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, cur.Retired())
	require.NoError(t, err)

	srv, err := hub.New(hub.ServerConfig{
		HubID:               "hub-e2e-snap-filtered",
		DevAuthToken:        "e2e-dev-token",
		SharedSigningSecret: "test-e2e-snap-flt-secret-32byte!",
		BrokerAuthConfig:    hub.DefaultBrokerAuthConfig(),
		Experiments:         reg,
	}, st)
	require.NoError(t, err)

	loc, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "local",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	srv.SetStorage(loc)

	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	brokerID := api.NewUUID()
	brokerKey := []byte("test-broker-snap-flt-hmac-key-0123")
	require.NoError(t, st.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:   brokerID,
		Name: "e2e-snap-filtered-broker",
		Slug: "e2e-snap-filtered-broker",
	}))
	require.NoError(t, st.CreateBrokerSecret(ctx, &store.BrokerSecret{
		BrokerID:  brokerID,
		SecretKey: brokerKey,
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
		CreatedAt: time.Now().UTC(),
		Status:    store.BrokerSecretStatusActive,
	}))

	proj := &store.Project{
		ID:   api.NewUUID(),
		Slug: "e2e-snap-filtered-proj",
		Name: "E2E Snap Filtered Project",
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	runID := "run-" + api.NewUUID()
	ag := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "e2e-snap-filtered-agent",
		Name:            "e2e-snap-filtered-agent",
		ProjectID:       proj.ID,
		RuntimeBrokerID: brokerID,
		RunID:           runID,
		OwnerID:         hub.DevUserID,
		CreatedBy:       hub.DevUserID,
		AppliedConfig: &store.AgentAppliedConfig{
			Harness:       "opencode",
			HarnessConfig: "opencode-default",
		},
		Template: "developer",
	}
	require.NoError(t, st.CreateAgent(ctx, ag))

	hubID := srv.HubID()
	_, err = st.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:         runID,
		HubID:         hubID,
		ProjectID:     proj.ID,
		AgentID:       ag.ID,
		AgentSlug:     ag.Slug,
		Harness:       "opencode",
		HarnessConfig: "opencode-default",
		Template:      "developer",
	})
	require.NoError(t, err)

	agentTok, cred, err := srv.GetAgentTokenService().SignAgentToken(hub.AgentTokenGrant{
		AgentID:   ag.ID,
		ProjectID: proj.ID,
		Scopes:    []hub.AgentTokenScope{hub.ScopeAgentStatusUpdate},
	}, runID)
	require.NoError(t, err)
	require.NoError(t, st.CreateAgentCredential(ctx, cred))

	// 2. In-container shipper baselines empty home, then opencode creates
	//    opencode.db in WAL mode with allowlisted tables + credential table
	//    and ships gen 0 via allowlist_copy.
	const (
		credCanaryGen0 = "CANARY_E2E_OC2_CRED_GEN0_aaa111"
		credCanaryWAL  = "CANARY_E2E_OC2_CRED_WAL_bbb222"
	)
	homeDir := t.TempDir()
	rel := ".local/share/opencode/opencode.db"
	dbPath := filepath.Join(homeDir, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))

	agentClient := scionhub.NewClientWithConfig(httpSrv.URL, agentTok, ag.ID)
	inContainerShipper, err := shipper.New(shipper.Config{
		HomeDir:     homeDir,
		RunID:       runID,
		Harness:     "opencode",
		OriginHubID: hubID,
		Uploader:    scionhub.NewTrajectoryUploader(agentClient),
	})
	require.NoError(t, err)
	_, err = inContainerShipper.Baseline(ctx)
	require.NoError(t, err)

	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	_, err = db.Exec(`
		PRAGMA journal_mode = WAL;
		CREATE TABLE project (id TEXT PRIMARY KEY, name TEXT);
		CREATE TABLE session_v2 (id TEXT PRIMARY KEY, project_id TEXT, title TEXT);
		CREATE TABLE session_message (id TEXT PRIMARY KEY, session_id TEXT, seq INTEGER, data TEXT);
		CREATE TABLE session_part (message_id TEXT, ordinal INTEGER, session_id TEXT, type TEXT, data TEXT, PRIMARY KEY (message_id, ordinal));
		CREATE TABLE credential (provider TEXT PRIMARY KEY, token TEXT);
		INSERT INTO project VALUES ('p1', 'scion');
		INSERT INTO session_v2 VALUES ('s1', 'p1', 'pre-stop-session');
		INSERT INTO session_message VALUES ('m1', 's1', 1, '{"tokens":42}');
		INSERT INTO session_part VALUES ('m1', 0, 's1', 'text', '{"text":"ok"}');
		INSERT INTO credential VALUES ('anthropic', '` + credCanaryGen0 + `');
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	r0, err := inContainerShipper.RunRound(ctx, shipper.RoundOptions{Reason: shipper.ReasonPeriodic})
	require.NoError(t, err)
	require.Empty(t, r0.ArtifactErrors)
	require.Greater(t, r0.SegmentsShipped, 0)

	// Verify gen 0 in Hub storage uses allowlist_copy and contains zero credential canary bytes.
	rowsBefore, err := envQueryTrajectorySegments(ctx, entClient, ag.ID, runID)
	require.NoError(t, err)
	require.NotEmpty(t, rowsBefore)
	for _, r := range rowsBefore {
		require.Equal(t, 0, r.Generation)
		require.NotNil(t, r.SnapshotMethod)
		assert.Equal(t, telemetrycontract.TrajectorySnapshotMethodAllowlistCopy, *r.SnapshotMethod)
	}
	gen0Bytes := reassembleGeneration(t, ctx, loc, rowsBefore, 0)
	assert.False(t, bytes.Contains(gen0Bytes, []byte(credCanaryGen0)), "gen 0 allowlist_copy must not contain credential canary")

	// 3. Post-snapshot writes (including new credential row) left uncheckpointed in opencode.db-wal.
	pinDB, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pinDB.Close() })
	pinTx, err := pinDB.Begin()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pinTx.Rollback() })
	var pinCnt int
	require.NoError(t, pinTx.QueryRow(`SELECT COUNT(*) FROM session_v2`).Scan(&pinCnt))
	require.Equal(t, 1, pinCnt)

	writerDB, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	_, err = writerDB.Exec(`PRAGMA wal_autocheckpoint = 0;`)
	require.NoError(t, err)
	_, err = writerDB.Exec(`INSERT INTO session_v2 VALUES ('s2', 'p1', 'post-crash-wal');`)
	require.NoError(t, err)
	_, err = writerDB.Exec(`INSERT INTO credential VALUES ('openai', '` + credCanaryWAL + `');`)
	require.NoError(t, err)
	require.NoError(t, writerDB.Close())

	walStat, err := os.Stat(dbPath + "-wal")
	require.NoError(t, err, "expected uncheckpointed -wal file on disk")
	require.Greater(t, walStat.Size(), int64(0))

	// 4. Container stops; host broker runs pre_delete harvest.
	hc, err := hubclient.New(httpSrv.URL, hubclient.WithHMACAuth(brokerID, brokerKey))
	require.NoError(t, err)
	bhc, ok := hc.(hubclient.BrokerHarvestClient)
	require.True(t, ok)

	eng := harvest.New(harvest.Config{
		Hub:   harvest.NewHubClientAdapter(bhc, brokerID),
		HubID: hubID,
	})
	rep := eng.Harvest(ctx, harvest.Target{
		AgentID:      ag.ID,
		Slug:         ag.Slug,
		ProjectID:    proj.ID,
		RunID:        runID,
		Harness:      "opencode",
		HomeDir:      homeDir,
		RuntimeName:  "docker",
		HomeReadable: true,
	}, harvest.TriggerPreDelete)

	require.Equal(t, harvest.OutcomeNothingPending, rep.Outcome, "report=%+v", rep)
	assert.Equal(t, harvest.TrajectoryNothingPending, rep.Trajectory)
	assert.Equal(t, 0, rep.SegmentsCommitted, "broker harvest must ship 0 segments for table-filtered opencode.db")

	// 5. Confirm no new segments and zero raw_copy_tar segments exist in Hub storage.
	rowsAfter, err := envQueryTrajectorySegments(ctx, entClient, ag.ID, runID)
	require.NoError(t, err)
	assert.Len(t, rowsAfter, len(rowsBefore), "broker harvest must not create any new segments for opencode.db")
	for _, r := range rowsAfter {
		require.NotNil(t, r.SnapshotMethod)
		assert.NotEqual(t, telemetrycontract.TrajectorySnapshotMethodRawCopyTar, *r.SnapshotMethod)
		assert.Equal(t, telemetrycontract.TrajectorySnapshotMethodAllowlistCopy, *r.SnapshotMethod)
	}
}

func initPinnedAntigravitySchema(t *testing.T, db *sql.DB) {
	t.Helper()
	schema := shipper.PinnedAntigravitySQLiteSchema()
	tables := make([]string, 0, len(schema))
	for tbl := range schema {
		tables = append(tables, tbl)
	}
	sort.Strings(tables)
	for _, tbl := range tables {
		cols := schema[tbl]
		colDefs := make([]string, 0, len(cols))
		for _, col := range cols {
			colDefs = append(colDefs, `"`+strings.ReplaceAll(col, `"`, `""`)+`"`)
		}
		stmt := `CREATE TABLE "` + strings.ReplaceAll(tbl, `"`, `""`) + `" (` + strings.Join(colDefs, ", ") + `);`
		_, err := db.Exec(stmt)
		require.NoError(t, err, "create pinned table %s", tbl)
	}
}

func envQueryTrajectorySegments(ctx context.Context, client *ent.Client, agentID, runID string) ([]*ent.TrajectorySegment, error) {
	return client.TrajectorySegment.Query().
		Where(
			trajectorysegment.AgentIDEQ(agentID),
			trajectorysegment.RunIDEQ(runID),
		).
		All(ctx)
}
