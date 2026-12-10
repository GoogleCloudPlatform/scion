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
	"database/sql"
	"fmt"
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

// buildScaledOpencodeDBFile builds a synthetic OpenCode 2.5.0 SQLite DB on disk
// of approximately targetBytes (streamed from disk rather than buffered in Go
// heap) to exercise streaming O(1) per-message memory slope.
func buildScaledOpencodeDBFile(tb testing.TB, dir, name string, targetBytes int64) (string, int64) {
	tb.Helper()
	dbPath := filepath.Join(dir, name)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		tb.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(opencode250Schema); err != nil {
		_ = db.Close()
		tb.Fatalf("create schema: %v", err)
	}

	// Each assistant turn (1 session_message + 1 text session_part) is ~2.2 KiB
	// in SQLite storage (payload ~1.8 KiB padding + row/B-tree overhead).
	const approxBytesPerTurn = 2200
	numTurns := int(targetBytes / approxBytesPerTurn)
	if numTurns < 100 {
		numTurns = 100
	}

	tx, err := db.Begin()
	if err != nil {
		_ = db.Close()
		tb.Fatalf("begin tx: %v", err)
	}
	if _, err := tx.Exec(`INSERT INTO project VALUES ('proj_slope','/workspace','git','scion',1796863800000,1796863800000,1796863800000,'[]')`); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		tb.Fatalf("insert project: %v", err)
	}
	if _, err := tx.Exec(`INSERT INTO session_v2 VALUES ('ses_slope','proj_slope',NULL,NULL,NULL,'slope','/workspace','Slope','2.5.0',0,0,0,0,0,0,'build','{"id":"claude-sonnet-4-6","providerID":"anthropic"}',1796863800000,1796863900000,'succeeded')`); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		tb.Fatalf("insert session_v2: %v", err)
	}

	msgStmt, err := tx.Prepare(`INSERT INTO session_message VALUES (?, 'ses_slope', 'assistant', ?, ?, ?, ?)`)
	if err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		tb.Fatalf("prepare msg: %v", err)
	}
	partStmt, err := tx.Prepare(`INSERT INTO session_part VALUES (?, 'ses_slope', 0, 'text', NULL, ?, ?, ?)`)
	if err != nil {
		_ = msgStmt.Close()
		_ = tx.Rollback()
		_ = db.Close()
		tb.Fatalf("prepare part: %v", err)
	}

	pad := strings.Repeat("0123456789abcdef", 100) // 1600 bytes per text part
	partJSON := fmt.Sprintf(`{"type":"text","text":"%s"}`, pad)

	const baseTS = int64(1796863800000)
	for i := 1; i <= numTurns; i++ {
		mid := fmt.Sprintf("msg_slope_%07d", i)
		ts := baseTS + int64(i)*1000
		msgJSON := fmt.Sprintf(`{"time":{"created":%d,"completed":%d},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"stop","cost":0.0005,"tokens":{"input":100,"output":25,"reasoning":5,"cache":{"read":10,"write":0}}}`, ts, ts+500)
		if _, err := msgStmt.Exec(mid, i, ts, ts+500, msgJSON); err != nil {
			_ = partStmt.Close()
			_ = msgStmt.Close()
			_ = tx.Rollback()
			_ = db.Close()
			tb.Fatalf("insert msg %d: %v", i, err)
		}
		if _, err := partStmt.Exec(mid, ts, ts+500, partJSON); err != nil {
			_ = partStmt.Close()
			_ = msgStmt.Close()
			_ = tx.Rollback()
			_ = db.Close()
			tb.Fatalf("insert part %d: %v", i, err)
		}
	}

	if err := partStmt.Close(); err != nil {
		tb.Fatalf("close partStmt: %v", err)
	}
	if err := msgStmt.Close(); err != nil {
		tb.Fatalf("close msgStmt: %v", err)
	}
	if err := tx.Commit(); err != nil {
		tb.Fatalf("commit tx: %v", err)
	}
	if err := db.Close(); err != nil {
		tb.Fatalf("close sqlite: %v", err)
	}
	fi, err := os.Stat(dbPath)
	if err != nil {
		tb.Fatalf("stat db: %v", err)
	}
	return dbPath, fi.Size()
}

// TestOpencodeConverter_MemorySlope verifies O(requests) memory growth across
// 25 MiB vs 100 MiB synthetic OpenCode 2.5.0 SQLite snapshots using
// kittest.CheckMemorySlope.
func TestOpencodeConverter_MemorySlope(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping memory slope test in -short mode")
	}
	dbDir := t.TempDir()
	workDir := t.TempDir()
	res := kittest.CheckMemorySlope(t, opencode.New(), func(targetBytes int64) convert.Input {
		dbName := fmt.Sprintf("opencode-slope-%d.db", targetBytes)
		dbPath, size := buildScaledOpencodeDBFile(t, dbDir, dbName, targetBytes)
		f, err := os.Open(dbPath)
		if err != nil {
			t.Fatalf("open db %s: %v", dbPath, err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return convert.Input{
			HarnessVersion: "2.5.0",
			WorkDir:        workDir,
			Files: []convert.File{{
				NativeRelativePath: ".local/share/opencode/opencode.db",
				Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
				SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodAllowlistCopy,
				Generation:         0,
				Size:               size,
				Reader:             f,
			}},
		}
	}, kittest.MemorySlopeConfig{
		SmallBytes:         25 << 20,
		LargeBytes:         100 << 20,
		SampleEveryRecords: 5000,
	})
	t.Logf("memory slope: small=%d KiB (%d usage, %d steps) large=%d KiB (%d usage, %d steps) slope=%.2f B/req projected_2GiB=%.1f MiB",
		res.SmallHeapBytes/1024, res.SmallUsage, res.SmallSteps,
		res.LargeHeapBytes/1024, res.LargeUsage, res.LargeSteps,
		res.BytesPerRequest, res.Projected2GiBMiB)
}
