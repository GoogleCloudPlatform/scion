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
			`{"type":"model_change","id":"mc0","parentId":"","timestamp":"2026-11-29T18:00:00.1Z","provider":"anthropic","modelId":"claude-sonnet-4-5"}` + "\n"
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
