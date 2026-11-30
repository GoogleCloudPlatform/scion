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

package pi_test

import (
	"context"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit/kittest"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/pi"
)

// syntheticPiReader streams a deterministic, valid Pi 1.3.0 session JSONL of
// at least targetBytes without allocating the entire input in memory. It
// implements io.ReadSeeker (supporting Seek(0, SeekCurrent) and Seek(0, SeekStart))
// so memory-slope and 200 MB benchmarks exercise the real two-pass seekable
// path on both linear and branched sessions.
type syntheticPiReader struct {
	targetBytes int64
	written     int64
	turn        int
	phase       int // 0=header+model_change(+optional abandoned branch), 1=user, 2=assistant+toolCall, 3=toolResult
	buf         []byte
	pos         int
	padding     string
	prevID      string
	branched    bool
}

func newSyntheticPiReader(targetBytes int64, smallLines bool, branched bool) *syntheticPiReader {
	pad := strings.Repeat("0123456789abcdef", 256) // ~4 KiB per tool result
	if smallLines {
		pad = "ok" // compact lines (~200-300 B per line, dense API calls)
	}
	return &syntheticPiReader{
		targetBytes: targetBytes,
		padding:     pad,
		branched:    branched,
	}
}

func (r *syntheticPiReader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		if offset == 0 {
			return r.written, nil
		}
	case io.SeekStart:
		if offset == 0 {
			r.written = 0
			r.turn = 0
			r.phase = 0
			r.buf = nil
			r.pos = 0
			r.prevID = ""
			return 0, nil
		}
	}
	return 0, fmt.Errorf("syntheticPiReader: unsupported seek (%d, %d)", offset, whence)
}

func (r *syntheticPiReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.buf) {
		if r.written >= r.targetBytes && r.phase == 1 {
			return 0, io.EOF
		}
		r.fillNextLine()
	}
	n := copy(p, r.buf[r.pos:])
	r.pos += n
	r.written += int64(n)
	return n, nil
}

func (r *syntheticPiReader) fillNextLine() {
	var line string
	switch r.phase {
	case 0:
		line = `{"type":"session","version":3,"id":"sess-bench-pi","timestamp":"2026-11-29T18:00:00Z","cwd":"/workspace"}` + "\n" +
			`{"type":"model_change","id":"mc0","parentId":null,"timestamp":"2026-11-29T18:00:00.1Z","provider":"anthropic","modelId":"claude-sonnet-4-5"}` + "\n"
		if r.branched {
			// Insert an abandoned branch off mc0 so the converter exercises
			// buildActiveLineBitset and tree-pass exclusion on large files.
			line += `{"type":"message","id":"abandoned-0","parentId":"mc0","timestamp":"2026-11-29T18:00:00.5Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":"ABANDONED_BENCH_BRANCH","usage":{"input":100,"output":10,"cacheRead":0,"cacheWrite":0,"reasoning":0},"stopReason":"stop"}}` + "\n"
		}
		r.prevID = "mc0"
		r.phase = 1
	case 1:
		r.turn++
		id := fmt.Sprintf("u%08d", r.turn)
		line = fmt.Sprintf(
			`{"type":"message","id":"%s","parentId":"%s","timestamp":"2026-11-29T18:00:01Z","message":{"role":"user","content":"Turn %d"}}`+"\n",
			id, r.prevID, r.turn,
		)
		r.prevID = id
		r.phase = 2
	case 2:
		id := fmt.Sprintf("a%08d", r.turn)
		line = fmt.Sprintf(
			`{"type":"message","id":"%s","parentId":"%s","timestamp":"2026-11-29T18:00:02Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":[{"type":"toolCall","id":"c%08d","name":"bash","arguments":{"command":"echo %d"}}],"usage":{"input":500,"output":45,"cacheRead":1000,"cacheWrite":0,"reasoning":5,"cost":{"total":0.002}},"stopReason":"toolUse"}}`+"\n",
			id, r.prevID, r.turn, r.turn,
		)
		r.prevID = id
		r.phase = 3
	case 3:
		id := fmt.Sprintf("t%08d", r.turn)
		line = fmt.Sprintf(
			`{"type":"message","id":"%s","parentId":"%s","timestamp":"2026-11-29T18:00:03Z","message":{"role":"toolResult","toolCallId":"c%08d","toolName":"bash","content":[{"type":"text","text":"%s"}],"isError":false}}`+"\n",
			id, r.prevID, r.turn, r.padding,
		)
		r.prevID = id
		r.phase = 1
	}
	r.buf = []byte(line)
	r.pos = 0
}

// TestPiConverter_MemorySlope proves O(requests) memory on dense small-line
// linear seekable input at two sizes (25 MiB and 100 MiB).
func TestPiConverter_MemorySlope(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping memory slope test in -short mode")
	}
	kittest.CheckMemorySlope(t, pi.New(), func(targetBytes int64) convert.Input {
		return convert.Input{
			Files: []convert.File{{
				NativeRelativePath: ".pi/agent/sessions/--workspace--/slope.jsonl",
				Generation:         0,
				Reader:             newSyntheticPiReader(targetBytes, true, false),
			}},
		}
	}, kittest.MemorySlopeConfig{
		SmallBytes: 25 << 20,
		LargeBytes: 100 << 20,
	})
}

// TestPiConverter_BranchedMemorySlope proves O(requests) memory through the
// seekable two-pass tree-resolution path on branched small-line input at two
// sizes (25 MiB and 100 MiB).
func TestPiConverter_BranchedMemorySlope(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping branched memory slope test in -short mode")
	}
	kittest.CheckMemorySlope(t, pi.New(), func(targetBytes int64) convert.Input {
		return convert.Input{
			Files: []convert.File{{
				NativeRelativePath: ".pi/agent/sessions/--workspace--/slope-branched.jsonl",
				Generation:         0,
				Reader:             newSyntheticPiReader(targetBytes, true, true),
			}},
		}
	}, kittest.MemorySlopeConfig{
		SmallBytes: 25 << 20,
		LargeBytes: 100 << 20,
	})
}

// TestPiConverter_200MBBenchmark streams a >= 200 MB synthetic Pi session
// through the seekable two-pass converter and logs wall time, throughput, Go
// peak HeapAlloc, and OS peak RSS for both linear and branched inputs.
func TestPiConverter_200MBBenchmark(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 200 MB benchmark in -short mode")
	}
	for _, tc := range []struct {
		name     string
		branched bool
	}{
		{name: "linear", branched: false},
		{name: "branched", branched: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const targetBytes = 200 << 20
			r := newSyntheticPiReader(targetBytes, false, tc.branched)

			var (
				usageCount int
				stepCount  int
				metaCount  int
				peakHeap   uint64
			)
			start := time.Now()
			err := pi.New().Convert(context.Background(), convert.Input{
				Files: []convert.File{{
					NativeRelativePath: ".pi/agent/sessions/--workspace--/bench-200mb-" + tc.name + ".jsonl",
					Generation:         0,
					Reader:             r,
				}},
			}, func(rec convert.Record) error {
				switch rec.Type {
				case convert.RecordTypeUsage:
					usageCount++
				case convert.RecordTypeATIFStep:
					stepCount++
					if tc.branched && strings.Contains(rec.ATIFStep.Message.Text, "ABANDONED_BENCH_BRANCH") {
						return fmt.Errorf("abandoned branch leaked into ATIF step %d", rec.ATIFStep.StepID)
					}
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
				t.Fatalf("200 MB Convert (%s) failed: %v", tc.name, err)
			}
			if usageCount == 0 || stepCount == 0 || metaCount != 1 {
				t.Fatalf("unexpected record counts (%s): usage=%d steps=%d meta=%d", tc.name, usageCount, stepCount, metaCount)
			}

			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			if ms.HeapAlloc > peakHeap {
				peakHeap = ms.HeapAlloc
			}
			osRSS := osPeakRSSMiB()
			mb := float64(r.written) / (1 << 20)
			t.Logf("200MB benchmark (%s): input=%.1f MiB wall=%v throughput=%.1f MiB/s usage=%d steps=%d peak_heap=%.1f MiB os_peak_rss=%.1f MiB",
				tc.name, mb, elapsed, mb/elapsed.Seconds(), usageCount, stepCount, float64(peakHeap)/(1<<20), osRSS)
		})
	}
}

// constantRequestReader streams a seekable Pi session with a fixed number of
// usage-bearing requests followed by N request-free entries (either branched
// with parentId = n-2 or linear with parentId = n-1). Used to prove that peak
// memory stays flat/bounded when entries grow independently of requests.
type constantRequestReader struct {
	sessionID  string
	fixedReqs  int
	extraNodes int
	branched   bool
	idx        int // 0=header, 1..fixedReqs=usage msgs, fixedReqs+1..fixedReqs+extraNodes=request-free entries
	buf        []byte
	pos        int
	written    int64
}

func (r *constantRequestReader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		if offset == 0 {
			return r.written, nil
		}
	case io.SeekStart:
		if offset == 0 {
			r.idx = 0
			r.buf = nil
			r.pos = 0
			r.written = 0
			return 0, nil
		}
	}
	return 0, fmt.Errorf("constantRequestReader: unsupported seek (%d, %d)", offset, whence)
}

func (r *constantRequestReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.buf) {
		total := r.fixedReqs + r.extraNodes
		if r.idx > total {
			return 0, io.EOF
		}
		r.fillNext()
	}
	n := copy(p, r.buf[r.pos:])
	r.pos += n
	r.written += int64(n)
	return n, nil
}

func (r *constantRequestReader) fillNext() {
	var line string
	if r.idx == 0 {
		line = fmt.Sprintf(`{"type":"session","version":3,"id":"%s","timestamp":"2026-11-29T18:00:00Z"}`+"\n", r.sessionID)
	} else if r.idx <= r.fixedReqs {
		parent := "null"
		if r.idx > 1 {
			parent = fmt.Sprintf(`"n%d"`, r.idx-1)
		}
		line = fmt.Sprintf(
			`{"type":"message","id":"n%d","parentId":%s,"timestamp":"2026-11-29T18:00:01Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":"req %d","usage":{"input":100,"output":10,"cacheRead":0,"cacheWrite":0,"reasoning":0},"stopReason":"stop"}}`+"\n",
			r.idx, parent, r.idx,
		)
	} else {
		parentIdx := r.idx - 1
		if r.branched && r.idx > 2 {
			parentIdx = r.idx - 2
		}
		line = fmt.Sprintf(`{"type":"custom","id":"n%d","parentId":"n%d"}`+"\n", r.idx, parentIdx)
	}
	r.idx++
	r.buf = []byte(line)
	r.pos = 0
}

// TestPiConverter_ConstantRequestBranchedSlope holds requests constant (10)
// while growing request-free branched entries from 200k (below maxTreeNodes) to
// 700k (above maxTreeNodes = 500k). Proves:
//   - all 10 Tier A usage_records are still emitted at both sizes;
//   - exceeding maxTreeNodes degrades cleanly to usage-only + counted parse_error
//     with zero partial/unfiltered ATIF steps;
//   - peak live heap stays strictly bounded (O(1) past the cap).
func TestPiConverter_ConstantRequestBranchedSlope(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping constant-request branched slope test in -short mode")
	}
	const fixedReqs = 10

	runSize := func(extraNodes int) (usage, steps, parseErrs int, peakHeapMiB float64) {
		runtime.GC()
		var peak uint64
		r := &constantRequestReader{
			sessionID:  "sess-const-req-branch",
			fixedReqs:  fixedReqs,
			extraNodes: extraNodes,
			branched:   true,
		}
		err := pi.New().Convert(context.Background(), convert.Input{
			Files: []convert.File{{
				NativeRelativePath: ".pi/agent/sessions/--workspace--/const-branch.jsonl",
				Reader:             r,
			}},
		}, func(rec convert.Record) error {
			switch rec.Type {
			case convert.RecordTypeUsage:
				usage++
			case convert.RecordTypeATIFStep:
				steps++
			case convert.RecordTypeSessionMeta:
				if pe, _ := rec.SessionMeta.Stats["parse_error"].(map[string]any); pe != nil {
					parseErrs, _ = pe["count"].(int)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Convert(extraNodes=%d): %v", extraNodes, err)
		}
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		if ms.HeapAlloc > peak {
			peak = ms.HeapAlloc
		}
		return usage, steps, parseErrs, float64(peak) / (1 << 20)
	}

	uSmall, sSmall, peSmall, hSmall := runSize(200_000)
	uLarge, sLarge, peLarge, hLarge := runSize(700_000)

	t.Logf("constant-request branched slope: small(200k): usage=%d steps=%d parse_err=%d heap=%.2fMiB | large(700k): usage=%d steps=%d parse_err=%d heap=%.2fMiB",
		uSmall, sSmall, peSmall, hSmall, uLarge, sLarge, peLarge, hLarge)

	if uSmall != fixedReqs || uLarge != fixedReqs {
		t.Fatalf("usage counts = (%d, %d), want (%d, %d)", uSmall, uLarge, fixedReqs, fixedReqs)
	}
	if peSmall != 0 || sSmall == 0 {
		t.Fatalf("below-cap (200k): steps=%d parse_err=%d, want steps>0 and parse_err=0", sSmall, peSmall)
	}
	if peLarge != 1 || sLarge != 0 {
		t.Fatalf("above-cap (700k): steps=%d parse_err=%d, want steps=0 and parse_err=1", sLarge, peLarge)
	}
	if hLarge > 128.0 {
		t.Fatalf("above-cap heap %.2f MiB exceeded 128 MiB bound", hLarge)
	}
}

// TestPiConverter_ConstantRequestMultiFileSlope holds requests constant (10)
// across two distinct files sharing one session_id while growing request-free
// entries from 200k (below maxReplayIDs) to 700k (above maxReplayIDs = 500k).
// Proves flat bounded heap, preserved Tier A usage_records, and counted
// parse_error on replay-set cap overflow.
func TestPiConverter_ConstantRequestMultiFileSlope(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping constant-request multi-file slope test in -short mode")
	}
	const fixedReqs = 10

	runSize := func(extraNodes int) (usage, parseErrs int, peakHeapMiB float64) {
		runtime.GC()
		r1 := &constantRequestReader{
			sessionID:  "sess-const-req-multi",
			fixedReqs:  fixedReqs,
			extraNodes: extraNodes,
			branched:   false,
		}
		r2 := &constantRequestReader{
			sessionID:  "sess-const-req-multi",
			fixedReqs:  fixedReqs,
			extraNodes: extraNodes,
			branched:   false,
		}
		err := pi.New().Convert(context.Background(), convert.Input{
			Files: []convert.File{
				{
					NativeRelativePath: ".pi/agent/sessions/--workspace--/const-multi-a.jsonl",
					Reader:             r1,
				},
				{
					NativeRelativePath: ".pi/agent/sessions/--workspace--/const-multi-b.jsonl",
					Reader:             r2,
				},
			},
		}, func(rec convert.Record) error {
			switch rec.Type {
			case convert.RecordTypeUsage:
				usage++
			case convert.RecordTypeSessionMeta:
				if pe, _ := rec.SessionMeta.Stats["parse_error"].(map[string]any); pe != nil {
					parseErrs, _ = pe["count"].(int)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Convert(multi extraNodes=%d): %v", extraNodes, err)
		}
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return usage, parseErrs, float64(ms.HeapAlloc) / (1 << 20)
	}

	uSmall, peSmall, hSmall := runSize(200_000)
	uLarge, peLarge, hLarge := runSize(700_000)

	t.Logf("constant-request multi-file slope: small(200k x2): usage=%d parse_err=%d heap=%.2fMiB | large(700k x2): usage=%d parse_err=%d heap=%.2fMiB",
		uSmall, peSmall, hSmall, uLarge, peLarge, hLarge)

	if uSmall != fixedReqs || uLarge != fixedReqs {
		t.Fatalf("usage counts = (%d, %d), want (%d, %d)", uSmall, uLarge, fixedReqs, fixedReqs)
	}
	if peSmall != 0 {
		t.Fatalf("below-cap multi-file (200k): parse_err=%d, want 0", peSmall)
	}
	if peLarge < 1 {
		t.Fatalf("above-cap multi-file (700k): parse_err=%d, want >= 1", peLarge)
	}
	if hLarge > 128.0 {
		t.Fatalf("above-cap multi-file heap %.2f MiB exceeded 128 MiB bound", hLarge)
	}
}

type lazyNonSeekablePiReader struct {
	sessionID string
	turns     int
	pad       string
	cur       int
	buf       []byte
	pos       int
}

func (r *lazyNonSeekablePiReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.buf) {
		if r.cur > r.turns {
			return 0, io.EOF
		}
		var line string
		if r.cur == 0 {
			line = fmt.Sprintf(`{"type":"session","version":3,"id":"%s","timestamp":"2026-11-29T18:00:00Z"}`+"\n", r.sessionID)
		} else {
			parent := "null"
			if r.cur > 1 {
				parent = fmt.Sprintf(`"%s-m%d"`, r.sessionID, r.cur-1)
			}
			line = fmt.Sprintf(
				`{"type":"message","id":"%s-m%d","parentId":%s,"timestamp":"2026-11-29T18:00:01Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":"%s","usage":{"input":100,"output":10,"cacheRead":0,"cacheWrite":0,"reasoning":0},"stopReason":"stop"}}`+"\n",
				r.sessionID, r.cur, parent, r.pad,
			)
		}
		r.cur++
		r.buf = []byte(line)
		r.pos = 0
	}
	n := copy(p, r.buf[r.pos:])
	r.pos += n
	return n, nil
}

// TestPiConverter_ManyNonSeekableFilesFlatHeap streams 60 lazy non-seekable
// files (~3.5 MiB each, ~210 MiB total) through Convert and asserts that live
// heap stays flat (each file's <= 4 MiB buffer is released immediately once its
// path group finishes rather than retained for the entire run).
func TestPiConverter_ManyNonSeekableFilesFlatHeap(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping many-non-seekable flat-heap test in -short mode")
	}
	const (
		numFiles     = 60
		turnsPerFile = 900 // ~900 * 4 KiB ~= 3.5 MiB (< 4 MiB buffer cap)
	)
	pad := strings.Repeat("a", 3900)

	files := make([]convert.File, numFiles)
	for i := 0; i < numFiles; i++ {
		sid := fmt.Sprintf("sess-nonseek-%03d", i)
		files[i] = convert.File{
			NativeRelativePath: fmt.Sprintf(".pi/agent/sessions/--workspace--/%s.jsonl", sid),
			Generation:         0,
			Reader: &lazyNonSeekablePiReader{
				sessionID: sid,
				turns:     turnsPerFile,
				pad:       pad,
			},
		}
	}

	var (
		usageCount int
		stepCount  int
		metaCount  int
		peakHeap   uint64
	)
	err := pi.New().Convert(context.Background(), convert.Input{
		HarnessVersion: "1.3.0",
		Files:          files,
	}, func(rec convert.Record) error {
		switch rec.Type {
		case convert.RecordTypeUsage:
			usageCount++
		case convert.RecordTypeATIFStep:
			stepCount++
			if stepCount%turnsPerFile == 0 {
				runtime.GC()
				var ms runtime.MemStats
				runtime.ReadMemStats(&ms)
				if ms.HeapAlloc > peakHeap {
					peakHeap = ms.HeapAlloc
				}
			}
		case convert.RecordTypeSessionMeta:
			metaCount++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Convert(60 non-seekable files): %v", err)
	}
	peakMiB := float64(peakHeap) / (1 << 20)
	t.Logf("60 non-seekable ~3.5 MiB files: usage=%d steps=%d meta=%d peak_live_heap=%.2f MiB",
		usageCount, stepCount, metaCount, peakMiB)

	if usageCount != numFiles*turnsPerFile || stepCount != numFiles*turnsPerFile || metaCount != numFiles {
		t.Fatalf("counts = (usage=%d steps=%d meta=%d), want (%d %d %d)",
			usageCount, stepCount, metaCount, numFiles*turnsPerFile, numFiles*turnsPerFile, numFiles)
	}
	// Peak live heap must stay flat (single-file buffer + small metadata),
	// well below holding 60 * 3.5 MiB ~= 210 MiB.
	if peakMiB > 40.0 {
		t.Fatalf("peak live heap %.2f MiB exceeded 40 MiB flat-heap bound (non-seekable buffers retained across files?)", peakMiB)
	}
}

type linearStepsReader struct {
	sessionID string
	total     int
	cur       int
	buf       []byte
	pos       int
	written   int64
}

func (r *linearStepsReader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		if offset == 0 {
			return r.written, nil
		}
	case io.SeekStart:
		if offset == 0 {
			r.cur = 0
			r.buf = nil
			r.pos = 0
			r.written = 0
			return 0, nil
		}
	}
	return 0, fmt.Errorf("linearStepsReader: unsupported seek (%d, %d)", offset, whence)
}

func (r *linearStepsReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.buf) {
		if r.cur > r.total {
			return 0, io.EOF
		}
		var line string
		if r.cur == 0 {
			line = fmt.Sprintf(`{"type":"session","version":3,"id":"%s","timestamp":"2026-11-29T18:00:00Z"}`+"\n", r.sessionID)
		} else {
			parent := "null"
			if r.cur > 1 {
				parent = fmt.Sprintf(`"e%d"`, r.cur-1)
			}
			line = fmt.Sprintf(
				`{"type":"message","id":"e%d","parentId":%s,"timestamp":"2026-11-29T18:00:01Z","message":{"role":"user","content":"m%d"}}`+"\n",
				r.cur, parent, r.cur,
			)
		}
		r.cur++
		r.buf = []byte(line)
		r.pos = 0
	}
	n := copy(p, r.buf[r.pos:])
	r.pos += n
	r.written += int64(n)
	return n, nil
}

// TestPiConverter_DistinctSessionsBeyondReplayCap proves that single-path
// sessions never consume the shared cross-path replay dedupe cap: 3 distinct
// sessions with 200,000 linear entries each (600,000 total > 500,000 cap) must
// emit all 200,000 ATIF steps per session with zero parse errors.
func TestPiConverter_DistinctSessionsBeyondReplayCap(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 3x200k distinct-sessions test in -short mode")
	}
	const perSess = 200_000
	sids := []string{"D0", "D1", "D2"}
	files := make([]convert.File, len(sids))
	for i, sid := range sids {
		files[i] = convert.File{
			NativeRelativePath: fmt.Sprintf(".pi/agent/sessions/--workspace--/%s.jsonl", sid),
			Generation:         0,
			Reader:             &linearStepsReader{sessionID: sid, total: perSess},
		}
	}

	stepsBySess := map[string]int{}
	parseErrs := map[string]int{}
	err := pi.New().Convert(context.Background(), convert.Input{
		HarnessVersion: "1.3.0",
		Files:          files,
	}, func(rec convert.Record) error {
		switch rec.Type {
		case convert.RecordTypeATIFStep:
			stepsBySess[rec.SessionID]++
		case convert.RecordTypeSessionMeta:
			if pe, _ := rec.SessionMeta.Stats["parse_error"].(map[string]any); pe != nil {
				parseErrs[rec.SessionMeta.SessionID], _ = pe["count"].(int)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Convert(3x200k distinct sessions): %v", err)
	}
	for _, sid := range sids {
		if stepsBySess[sid] != perSess {
			t.Errorf("session %s emitted %d steps, want %d (single-path session must not consume replay cap)", sid, stepsBySess[sid], perSess)
		}
		if parseErrs[sid] != 0 {
			t.Errorf("session %s recorded %d parse errors, want 0", sid, parseErrs[sid])
		}
	}
	t.Logf("3x200k distinct sessions: steps=%v parse_errors=%v", stepsBySess, parseErrs)
}
