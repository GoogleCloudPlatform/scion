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
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/trajectorysegment"
	scionhub "github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/shipper"
)

func TestVerticalSlice_SnapshotShipReassembleAndDedupe(t *testing.T) {
	env := setupE2EForHarness(t, true, "antigravity")
	ctx := context.Background()

	rel := ".gemini/antigravity-cli/conversations/conv-e2e.db"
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
	_, err = db.Exec(`CREATE TABLE messages (id INTEGER PRIMARY KEY AUTOINCREMENT, text TEXT NOT NULL);`)
	require.NoError(t, err)
	for i := 0; i < 40; i++ {
		_, err = db.Exec(`INSERT INTO messages(text) VALUES (?);`, strings.Repeat("e2e-snap-row-", 20))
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
	require.NoError(t, re0DB.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&cnt0))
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
	_, err = db2.Exec(`INSERT INTO messages(text) VALUES (?);`, "row-41-after-change")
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
	require.NoError(t, re1DB.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&cnt1))
	require.NoError(t, re1DB.Close())
	assert.Equal(t, 41, cnt1)
}
