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

package opencode_test

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit/kittest"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/opencode"
	_ "modernc.org/sqlite"
)

func buildSchemaDriftDBBytes(tb testing.TB, ddl string) []byte {
	tb.Helper()
	dbPath := filepath.Join(tb.TempDir(), "drift.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		tb.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(ddl); err != nil {
		_ = db.Close()
		tb.Fatalf("exec ddl: %v", err)
	}
	if err := db.Close(); err != nil {
		tb.Fatalf("close sqlite: %v", err)
	}
	b, err := os.ReadFile(dbPath)
	if err != nil {
		tb.Fatalf("read sqlite: %v", err)
	}
	return b
}

// FuzzOpencodeConverter exercises opencode-1 against arbitrary raw snapshot
// bytes and structured hostile JSON payloads inside valid SQLite DBs,
// asserting all Track 2 L1 output invariants via kittest.CheckFuzzInvariants.
func FuzzOpencodeConverter(f *testing.F) {
	anthSeed, _ := os.ReadFile(filepath.Join("testdata", "anthropic_session.db"))
	vertexSeed, _ := os.ReadFile(filepath.Join("testdata", "vertex_ai_session.db"))
	forkSeed, _ := os.ReadFile(filepath.Join("testdata", "fork_and_subagent.db"))
	resumedSeed, _ := os.ReadFile(filepath.Join("testdata", "resumed_gen1.db"))
	driftMissingPart := buildSchemaDriftDBBytes(f, `CREATE TABLE session_v2 (id TEXT); CREATE TABLE session_message (id TEXT);`)
	driftWrongCols := buildSchemaDriftDBBytes(f, `CREATE TABLE session_v2 (id TEXT); CREATE TABLE session_message (id TEXT); CREATE TABLE session_part (id TEXT);`)

	// Valid DB seeds across snapshot methods and versions.
	f.Add(anthSeed, []byte(""), "2.5.0", uint8(1))
	f.Add(vertexSeed, []byte(""), "2.5.0", uint8(1))
	f.Add(forkSeed, []byte(""), "2.5.0", uint8(0))
	f.Add(resumedSeed, []byte(""), "3.0.0", uint8(1))
	f.Add(anthSeed, []byte(""), "2.5.0", uint8(2)) // rejected vacuum_into
	f.Add(anthSeed, []byte(""), "2.5.0", uint8(3)) // rejected raw_copy_tar

	// Schema-drift and corrupt SQLite seeds.
	f.Add(driftMissingPart, []byte(""), "2.5.0", uint8(1))
	f.Add(driftWrongCols, []byte(""), "2.5.0", uint8(1))
	f.Add([]byte(""), []byte(""), "", uint8(0))
	f.Add([]byte("not-sqlite"), []byte(""), "2.5.0", uint8(1))
	f.Add([]byte("SQLite format 3\x00corrupt-body"), []byte(""), "2.5.0", uint8(1))

	// Structured hostile JSON payloads injected into a valid SQLite DB.
	f.Add([]byte(nil), []byte(`{"time":{"created":1796863820937,"completed":1796863821086},"model":{"id":"`+strings.Repeat("m", 400)+`","providerID":"p\xff\xfe"},"finish":"error","cost":1e308,"tokens":{"input":9223372036854775807,"output":9223372036854775807,"reasoning":10,"cache":{"read":10,"write":10}},"error":{"type":"bad type!","status":400,"message":"secret"}}`), "2.5.0", uint8(1))
	f.Add([]byte(nil), []byte(`{"time":{"created":-1,"completed":999999999999999999},"model":"bare-model","finish":"stop","cost":-5,"tokens":{"input":-1,"output":0,"reasoning":0}}`), "", uint8(1))
	f.Add([]byte(nil), []byte(`{"text":"hello \xff\xfe\x00"}`), "1.0.0", uint8(0))

	methods := []string{
		"",
		telemetrycontract.TrajectorySnapshotMethodAllowlistCopy,
		telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		telemetrycontract.TrajectorySnapshotMethodRawCopyTar,
		telemetrycontract.TrajectorySnapshotMethodRawCopy,
		"bogus_method",
	}

	conv := opencode.NewWithOptions(opencode.Options{
		MaxSnapshotBytes: 2 << 20, // 2 MiB cap for fast fuzz iterations
	})

	f.Fuzz(func(t *testing.T, rawDB []byte, hostileJSON []byte, version string, methodIdx uint8) {
		method := methods[int(methodIdx)%len(methods)]

		// When hostileJSON is non-empty and rawDB is empty, synthesize a valid
		// SQLite DB containing the fuzz-controlled JSON in session_v2 /
		// session_message / session_part so fuzzing directly mutates JSON decode paths.
		payload := rawDB
		if len(payload) == 0 && len(hostileJSON) > 0 {
			payload = createFixtureDB(t, func(tb testing.TB, db *sql.DB) {
				sid := "ses_" + string(hostileJSON[:min(len(hostileJSON), 32)])
				j := string(hostileJSON)
				_, _ = db.Exec(`INSERT INTO session_v2 VALUES (?, 'p1', NULL, NULL, ?, 'slug', '/w', 'T', ?, 0, 0, 0, 0, 0, 0, 'build', ?, 1796863820000, 1796863821000, 'succeeded')`,
					sid, j, version, j)
				_, _ = db.Exec(`INSERT INTO session_message VALUES ('m_u', ?, 'user', 1, 1796863820100, 1796863820100, ?)`, sid, j)
				_, _ = db.Exec(`INSERT INTO session_message VALUES ('m_a', ?, 'assistant', 2, 1796863820200, 1796863820300, ?)`, sid, j)
				_, _ = db.Exec(`INSERT INTO session_message VALUES ('m_s', ?, 'synthetic', 3, 1796863820400, 1796863820400, ?)`, sid, j)
				_, _ = db.Exec(`INSERT INTO session_part VALUES ('m_a', ?, 0, 'text', NULL, 1796863820210, 1796863820210, ?)`, sid, j)
				_, _ = db.Exec(`INSERT INTO session_part VALUES ('m_a', ?, 1, 'reasoning', NULL, 1796863820220, 1796863820220, ?)`, sid, j)
				_, _ = db.Exec(`INSERT INTO session_part VALUES ('m_a', ?, 2, 'tool', 'call_1', 1796863820230, 1796863820230, ?)`, sid, j)
			})
		}

		makeInput := func() convert.Input {
			return convert.Input{
				HarnessVersion: version,
				WorkDir:        t.TempDir(),
				Files: []convert.File{{
					NativeRelativePath: ".local/share/opencode/opencode.db",
					Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
					SnapshotMethod:     method,
					Generation:         0,
					Size:               int64(len(payload)),
					Reader:             bytes.NewReader(payload),
				}},
			}
		}

		kittest.CheckFuzzInvariants(t, conv, makeInput)
	})
}
