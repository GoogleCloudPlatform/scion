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

package antigravity_test

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/antigravity"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit/kittest"
)

// syntheticTranscriptReader streams a synthetic Antigravity transcript_full.jsonl
// of at least targetBytes without materializing the full transcript in memory.
type syntheticTranscriptReader struct {
	targetBytes int64
	written     int64
	stepIdx     int64
	phase       int // 0=USER_INPUT, 1=PLANNER_RESPONSE(RUNNING), 2=PLANNER_RESPONSE(DONE), 3=GENERIC(tool output)
	buf         []byte
	pos         int
	padding     string
}

func newSyntheticTranscriptReader(targetBytes int64, smallLines bool) *syntheticTranscriptReader {
	pad := strings.Repeat("0123456789abcdef", 256) // ~4 KiB per tool output
	if smallLines {
		pad = "ok"
	}
	return &syntheticTranscriptReader{
		targetBytes: targetBytes,
		padding:     pad,
	}
}

func (r *syntheticTranscriptReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.buf) {
		if r.written >= r.targetBytes && r.phase == 0 {
			return 0, io.EOF
		}
		r.fillNextLine()
	}
	n := copy(p, r.buf[r.pos:])
	r.pos += n
	r.written += int64(n)
	return n, nil
}

func (r *syntheticTranscriptReader) fillNextLine() {
	var line string
	switch r.phase {
	case 0:
		r.stepIdx++
		line = fmt.Sprintf(
			`{"step_index":%d,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":"2026-11-26T13:33:20Z","content":"Turn %d"}`+"\n",
			r.stepIdx, r.stepIdx,
		)
		r.phase = 1
	case 1:
		r.stepIdx++
		line = fmt.Sprintf(
			`{"step_index":%d,"type":"PLANNER_RESPONSE","source":"MODEL","status":"RUNNING","created_at":"2026-11-26T13:33:21Z","model":"gemini-4-neon","thinking":"Thinking...","tool_calls":[]}`+"\n",
			r.stepIdx,
		)
		r.phase = 2
	case 2:
		line = fmt.Sprintf(
			`{"step_index":%d,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":"2026-11-26T13:33:22Z","model":"gemini-4-neon","thinking":"Checking step %d","tool_calls":[{"name":"run_command","args":{"CommandLine":"echo %d"}}]}`+"\n",
			r.stepIdx, r.stepIdx, r.stepIdx,
		)
		r.phase = 3
	case 3:
		r.stepIdx++
		line = fmt.Sprintf(
			`{"step_index":%d,"type":"GENERIC","source":"MODEL","status":"DONE","created_at":"2026-11-26T13:33:23Z","content":"%s"}`+"\n",
			r.stepIdx, r.padding,
		)
		r.phase = 0
	}
	r.buf = []byte(line)
	r.pos = 0
}

// buildScaledSlopeDBFile writes a synthetic SQLite DB with nCalls rows starting
// at idOffset to disk and returns its path (so the caller streams from disk
// instead of holding the full DB buffer in Go heap).
func buildScaledSlopeDBFile(t testing.TB, dir, name string, idOffset, nCalls int) string {
	t.Helper()
	dbPath := filepath.Join(dir, name)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE gen_metadata (idx INTEGER PRIMARY KEY, data BLOB); CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER, metadata BLOB);`); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	stmt, err := tx.Prepare(`INSERT INTO steps (idx, step_type, metadata) VALUES (?, 15, ?)`)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	baseSec := uint64(time.Date(2026, 11, 26, 13, 33, 25, 0, time.UTC).Unix())
	for i := 0; i < nCalls; i++ {
		id := idOffset + i
		blob := encodeTestStepMeta(testStepRow{
			idx:       int64(i + 1),
			stepType:  15,
			modelID:   1466,
			modelName: "gemini-4-neon",
			startSecs: baseSec + uint64(id),
			primary: &testPBUsage{
				modelID:    1466,
				hasInput:   true,
				input:      1500,
				hasOutput:  true,
				output:     120,
				hasCacheRd: true,
				cacheRead:  4000,
				hasReason:  true,
				reasoning:  40,
				hasNonReas: true,
				nonReason:  80,
				id11:       fmt.Sprintf("req-slope-%08d", id),
			},
		})
		if _, err := stmt.Exec(i+1, blob); err != nil {
			t.Fatalf("insert step %d: %v", i, err)
		}
	}
	if err := stmt.Close(); err != nil {
		t.Fatalf("close stmt: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit tx: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close sqlite: %v", err)
	}
	return dbPath
}

// TestAntigravityConverter_MemorySlope proves O(requests) memory on dense
// small-line input at two sizes (25 MiB and 100 MiB) using
// kittest.CheckMemorySlope.
func TestAntigravityConverter_MemorySlope(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping memory slope test in -short mode")
	}
	dbDir := t.TempDir()
	workDir := t.TempDir()
	res := kittest.CheckMemorySlope(t, antigravity.New(), func(targetBytes int64) convert.Input {
		// Scale DB calls proportionally to targetBytes across realistic
		// 500-call conversation DBs streamed from disk (~13k calls at 25 MiB,
		// ~52k calls at 100 MiB, measuring steady-state slope past the
		// 8192-root sharedDedupe cap).
		const callsPerDB = 500
		totalCalls := int(targetBytes / 2048)
		numDBs := (totalCalls + callsPerDB - 1) / callsPerDB
		if numDBs < 2 {
			numDBs = 2
		}
		files := make([]convert.File, 0, numDBs+1)
		for d := 0; d < numDBs; d++ {
			dbName := fmt.Sprintf("conv-slope-%d-%04d.db", targetBytes, d)
			dbPath := buildScaledSlopeDBFile(t, dbDir, dbName, d*callsPerDB, callsPerDB)
			f, err := os.Open(dbPath)
			if err != nil {
				t.Fatalf("open db %s: %v", dbPath, err)
			}
			t.Cleanup(func() { _ = f.Close() })
			files = append(files, convert.File{
				NativeRelativePath: ".gemini/antigravity-cli/conversations/" + dbName,
				Kind:               "snapshot",
				SnapshotMethod:     antigravity.SnapshotMethodVacuumInto,
				Generation:         0,
				Reader:             f,
			})
		}
		files = append(files, convert.File{
			NativeRelativePath: ".gemini/antigravity-cli/brain/conv-slope-0/.system_generated/logs/transcript_full.jsonl",
			Kind:               "jsonl_append",
			Generation:         0,
			Reader:             newSyntheticTranscriptReader(targetBytes, true),
		})
		return convert.Input{
			HarnessVersion: "1.5.18",
			WorkDir:        workDir,
			Files:          files,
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

// TestAntigravityConverter_200MBBenchmark streams a >= 200 MB synthetic
// Antigravity transcript + SQLite DB through the converter and logs wall time,
// throughput, Go peak HeapAlloc, and OS peak RSS.
func TestAntigravityConverter_200MBBenchmark(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 200 MB benchmark in -short mode")
	}
	const targetBytes = 200 << 20
	dbBytes := standardJoinedDB(t)
	r := newSyntheticTranscriptReader(targetBytes, false)

	var (
		usageCount int
		stepCount  int
		metaCount  int
		peakHeap   uint64
	)
	start := time.Now()
	err := antigravity.New().Convert(context.Background(), convert.Input{
		HarnessVersion: "1.5.18",
		WorkDir:        t.TempDir(),
		Files: []convert.File{
			{
				NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-bench-200mb.db",
				Kind:               "snapshot",
				SnapshotMethod:     antigravity.SnapshotMethodVacuumInto,
				Generation:         0,
				Size:               int64(len(dbBytes)),
				Reader:             bytes.NewReader(dbBytes),
			},
			{
				NativeRelativePath: ".gemini/antigravity-cli/brain/conv-bench-200mb/.system_generated/logs/transcript_full.jsonl",
				Kind:               "jsonl_append",
				Generation:         0,
				Reader:             r,
			},
		},
	}, func(rec convert.Record) error {
		switch rec.Type {
		case convert.RecordTypeUsage:
			usageCount++
		case convert.RecordTypeATIFStep:
			stepCount++
		case convert.RecordTypeSessionMeta:
			metaCount++
		}
		if (usageCount+stepCount)%20000 == 0 {
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			if ms.HeapAlloc > peakHeap {
				peakHeap = ms.HeapAlloc
			}
		}
		return nil
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("200 MB Convert failed: %v", err)
	}
	if usageCount != 2 || stepCount == 0 || metaCount != 1 {
		t.Fatalf("unexpected record counts: usage=%d steps=%d meta=%d", usageCount, stepCount, metaCount)
	}

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	if ms.HeapAlloc > peakHeap {
		peakHeap = ms.HeapAlloc
	}
	osRSS := osPeakRSSMiB()
	mb := float64(r.written+int64(len(dbBytes))) / (1 << 20)
	t.Logf("200MB benchmark: input=%.1f MiB wall=%v throughput=%.1f MiB/s usage=%d steps=%d peak_heap=%.1f MiB os_peak_rss=%.1f MiB",
		mb, elapsed, mb/elapsed.Seconds(), usageCount, stepCount, float64(peakHeap)/(1<<20), osRSS)
}
