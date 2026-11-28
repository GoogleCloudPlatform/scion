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

package claude_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/claude"
)

// syntheticTranscriptReader streams a synthetic Claude Code JSONL transcript
// of at least targetBytes without materializing the full payload in memory.
type syntheticTranscriptReader struct {
	targetBytes int64
	written     int64
	turn        int
	phase       int // 0=user, 1=assistant chunk1, 2=assistant chunk2+tool_use, 3=tool_result
	buf         []byte
	pos         int
	padding     string
	smallLines  bool
}

func newSyntheticTranscriptReader(targetBytes int64, smallLines bool) *syntheticTranscriptReader {
	pad := strings.Repeat("0123456789abcdef", 256) // ~4 KiB per tool output
	if smallLines {
		pad = "ok" // ~250-300 B per line (dense API calls & UUIDs)
	}
	return &syntheticTranscriptReader{
		targetBytes: targetBytes,
		padding:     pad,
		smallLines:  smallLines,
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
		r.turn++
		line = fmt.Sprintf(
			`{"type":"user","uuid":"u-%d","sessionId":"sess-bench","version":"2.1.296","timestamp":"2026-11-28T10:00:00Z","message":{"role":"user","content":"Turn %d"}}`+"\n",
			r.turn, r.turn,
		)
		r.phase = 1
	case 1:
		line = fmt.Sprintf(
			`{"type":"assistant","uuid":"a-%d-1","sessionId":"sess-bench","version":"2.1.296","timestamp":"2026-11-28T10:00:01Z","requestId":"req_%016d","message":{"id":"msg_%08d","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"thinking","thinking":"T%d"}],"usage":{"input_tokens":100,"output_tokens":10,"cache_read_input_tokens":500,"cache_creation_input_tokens":20}}}`+"\n",
			r.turn, r.turn, r.turn, r.turn,
		)
		r.phase = 2
	case 2:
		line = fmt.Sprintf(
			`{"type":"assistant","uuid":"a-%d-2","sessionId":"sess-bench","version":"2.1.296","timestamp":"2026-11-28T10:00:02Z","requestId":"req_%016d","costUSD":0.001,"message":{"id":"msg_%08d","role":"assistant","model":"claude-sonnet-4-6","stop_reason":"tool_use","content":[{"type":"text","text":"Run %d"},{"type":"tool_use","id":"toolu_%08d","name":"Bash","input":{"command":"echo ok"}}],"usage":{"input_tokens":120,"output_tokens":45,"cache_read_input_tokens":500,"cache_creation_input_tokens":20}}}`+"\n",
			r.turn, r.turn, r.turn, r.turn, r.turn,
		)
		r.phase = 3
	case 3:
		line = fmt.Sprintf(
			`{"type":"user","uuid":"tr-%d","sessionId":"sess-bench","version":"2.1.296","timestamp":"2026-11-28T10:00:03Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_%08d","content":"%s"}]}}`+"\n",
			r.turn, r.turn, r.padding,
		)
		r.phase = 0
	}
	r.buf = []byte(line)
	r.pos = 0
}

func measureStreamHeap(t *testing.T, targetBytes int64) (liveHeapBytes uint64, steps, usage int) {
	t.Helper()
	reader := newSyntheticTranscriptReader(targetBytes, true)
	conv := claude.New()

	var peakLive uint64
	err := conv.Convert(context.Background(), convert.Input{
		Files: []convert.File{
			{
				NativeRelativePath: ".claude/projects/-workspace/sess-bench.jsonl",
				Generation:         0,
				Reader:             reader,
			},
		},
		HarnessVersion: "2.1.296",
		RunID:          "run-stream-test",
	}, func(rec convert.Record) error {
		switch rec.Type {
		case convert.RecordTypeATIFStep:
			steps++
			if steps%20000 == 0 {
				runtime.GC()
				var ms runtime.MemStats
				runtime.ReadMemStats(&ms)
				if ms.HeapAlloc > peakLive {
					peakLive = ms.HeapAlloc
				}
			}
		case convert.RecordTypeUsage:
			usage++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Convert %.1f MiB small-line stream: %v", float64(targetBytes)/(1<<20), err)
	}
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	if after.HeapAlloc > peakLive {
		peakLive = after.HeapAlloc
	}
	return peakLive, steps, usage
}

// TestClaudeConverter_StreamingBoundedMemory verifies R4: compares 25 MiB vs
// 100 MiB (4x) of dense small-line transcripts (~250-300 B/line, hundreds of
// thousands of lines and tens of thousands of API calls) and asserts live heap
// remains near-flat and well below a fixed ceiling.
func TestClaudeConverter_StreamingBoundedMemory(t *testing.T) {
	heap25, steps25, usage25 := measureStreamHeap(t, 25<<20)
	heap100, steps100, usage100 := measureStreamHeap(t, 100<<20)

	t.Logf("25 MiB small-line:  steps=%d usage=%d peak_live_heap=%.2f MiB", steps25, usage25, float64(heap25)/(1<<20))
	t.Logf("100 MiB small-line: steps=%d usage=%d peak_live_heap=%.2f MiB", steps100, usage100, float64(heap100)/(1<<20))

	if steps100 < steps25*3 || usage100 < usage25*3 {
		t.Fatalf("expected ~4x records for 100 MiB vs 25 MiB: steps %d vs %d, usage %d vs %d", steps100, steps25, usage100, usage25)
	}

	const maxLiveHeapBytes = 32 << 20 // 32 MiB hard ceiling regardless of input size
	if heap100 > maxLiveHeapBytes {
		t.Fatalf("100 MiB live heap %.2f MiB exceeded fixed ceiling %.2f MiB (linear retention leak)",
			float64(heap100)/(1<<20), float64(maxLiveHeapBytes)/(1<<20))
	}

	var growth int64
	if heap100 > heap25 {
		growth = int64(heap100 - heap25)
	}
	const maxGrowthBytes = 8 << 20 // < 8 MiB growth for +75 MiB of small-line input
	if growth > maxGrowthBytes {
		t.Fatalf("heap grew by %.2f MiB from 25 MiB to 100 MiB (want <= %.2f MiB)",
			float64(growth)/(1<<20), float64(maxGrowthBytes)/(1<<20))
	}
}

func run200MBBenchmark(b *testing.B, smallLines bool) {
	const targetBytes = 205 << 20 // 205 MiB (> 200 MB)
	conv := claude.New()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reader := newSyntheticTranscriptReader(targetBytes, smallLines)
		start := time.Now()
		var steps, usage int
		var encodedBytes int64
		var peakHeapAlloc uint64

		err := conv.Convert(context.Background(), convert.Input{
			Files: []convert.File{
				{
					NativeRelativePath: ".claude/projects/-workspace/sess-bench.jsonl",
					Generation:         0,
					Reader:             reader,
				},
			},
			HarnessVersion: "2.1.296",
			RunID:          "run-bench-200mb",
		}, func(rec convert.Record) error {
			// Include JSON encoding in the benchmark so wall time and peak RSS
			// reflect the full converter + serialization path.
			if encoded, err := json.Marshal(rec); err != nil {
				return err
			} else {
				encodedBytes += int64(len(encoded)) + 1
			}
			switch rec.Type {
			case convert.RecordTypeATIFStep:
				steps++
				if steps%5000 == 0 {
					var ms runtime.MemStats
					runtime.ReadMemStats(&ms)
					if ms.HeapAlloc > peakHeapAlloc {
						peakHeapAlloc = ms.HeapAlloc
					}
				}
			case convert.RecordTypeUsage:
				usage++
			}
			return nil
		})
		if err != nil {
			b.Fatalf("Convert >=200MB: %v", err)
		}
		elapsed := time.Since(start)
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		if ms.HeapAlloc > peakHeapAlloc {
			peakHeapAlloc = ms.HeapAlloc
		}
		rssMiB := osPeakRSSMiB()

		b.SetBytes(reader.written)
		b.ReportMetric(float64(peakHeapAlloc)/(1<<20), "peak_heap_MiB")
		b.ReportMetric(float64(ms.Sys)/(1<<20), "runtime_sys_MiB")
		b.ReportMetric(rssMiB, "os_peak_rss_MiB")
		b.ReportMetric(elapsed.Seconds(), "wall_s")
		b.Logf("converted %.1f MiB (smallLines=%v) in %s: steps=%d usage=%d encoded=%.1f MiB peak_heap=%.1f MiB runtime_sys=%.1f MiB os_peak_rss=%.1f MiB",
			float64(reader.written)/(1<<20), smallLines, elapsed.Round(time.Millisecond), steps, usage,
			float64(encodedBytes)/(1<<20), float64(peakHeapAlloc)/(1<<20), float64(ms.Sys)/(1<<20), rssMiB)
	}
}

// BenchmarkClaudeConverter_200MB streams a >=200 MiB synthetic Claude Code
// transcript with ~4.6 KiB turns and reports wall time and peak memory.
func BenchmarkClaudeConverter_200MB(b *testing.B) {
	run200MBBenchmark(b, false)
}

// BenchmarkClaudeConverter_200MB_SmallLines streams a >=200 MiB synthetic
// Claude Code transcript with dense small lines (~280 B/line, ~180k API calls)
// and reports wall time and peak memory.
func BenchmarkClaudeConverter_200MB_SmallLines(b *testing.B) {
	run200MBBenchmark(b, true)
}
