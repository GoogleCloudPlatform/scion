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
}

func newSyntheticTranscriptReader(targetBytes int64) *syntheticTranscriptReader {
	// ~4 KiB deterministic padding per tool output to model realistic large transcripts.
	return &syntheticTranscriptReader{
		targetBytes: targetBytes,
		padding:     strings.Repeat("0123456789abcdef", 256),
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
			`{"type":"user","uuid":"u-%d","sessionId":"sess-bench","version":"2.1.296","timestamp":"2026-11-28T10:00:00Z","message":{"role":"user","content":"Synthetic turn %d prompt"}}`+"\n",
			r.turn, r.turn,
		)
		r.phase = 1
	case 1:
		line = fmt.Sprintf(
			`{"type":"assistant","uuid":"a-%d-1","sessionId":"sess-bench","version":"2.1.296","timestamp":"2026-11-28T10:00:01Z","requestId":"req_%08d","message":{"id":"msg_%08d","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"thinking","thinking":"Reasoning for turn %d"}],"usage":{"input_tokens":100,"output_tokens":10,"cache_read_input_tokens":500,"cache_creation_input_tokens":20}}}`+"\n",
			r.turn, r.turn, r.turn, r.turn,
		)
		r.phase = 2
	case 2:
		line = fmt.Sprintf(
			`{"type":"assistant","uuid":"a-%d-2","sessionId":"sess-bench","version":"2.1.296","timestamp":"2026-11-28T10:00:02Z","requestId":"req_%08d","costUSD":0.001,"message":{"id":"msg_%08d","role":"assistant","model":"claude-sonnet-4-6","stop_reason":"tool_use","content":[{"type":"text","text":"Executing tool for turn %d"},{"type":"tool_use","id":"toolu_%08d","name":"Bash","input":{"command":"echo ok"}}],"usage":{"input_tokens":120,"output_tokens":45,"cache_read_input_tokens":500,"cache_creation_input_tokens":20}}}`+"\n",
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

// TestClaudeConverter_StreamingBoundedMemory verifies that converting a 25 MiB
// streaming transcript keeps live heap memory well below the input size.
func TestClaudeConverter_StreamingBoundedMemory(t *testing.T) {
	const inputBytes = 25 << 20 // 25 MiB
	reader := newSyntheticTranscriptReader(inputBytes)
	conv := claude.New()

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	var steps, usage int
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
		case convert.RecordTypeUsage:
			usage++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Convert 25 MiB stream: %v", err)
	}

	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	if steps == 0 || usage == 0 {
		t.Fatalf("expected non-zero steps (%d) and usage (%d)", steps, usage)
	}
	// Live heap after GC must remain far smaller than the 25 MiB input.
	const maxLiveHeapBytes = 128 << 20
	if after.HeapAlloc > maxLiveHeapBytes {
		t.Fatalf("live HeapAlloc %d bytes exceeded %d bytes", after.HeapAlloc, maxLiveHeapBytes)
	}
	t.Logf("streamed %.1f MiB: steps=%d usage=%d heap_alloc=%.2f MiB heap_inuse=%.2f MiB",
		float64(reader.written)/(1<<20), steps, usage,
		float64(after.HeapAlloc)/(1<<20), float64(after.HeapInuse)/(1<<20))
}

// BenchmarkClaudeConverter_200MB streams a >=200 MiB synthetic Claude Code
// transcript and reports wall time and peak heap/sys memory (Sub-Gate 7a').
func BenchmarkClaudeConverter_200MB(b *testing.B) {
	const targetBytes = 205 << 20 // 205 MiB (> 200 MB)
	conv := claude.New()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reader := newSyntheticTranscriptReader(targetBytes)
		start := time.Now()
		var steps, usage int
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
			switch rec.Type {
			case convert.RecordTypeATIFStep:
				steps++
				if steps%2000 == 0 {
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

		b.SetBytes(reader.written)
		b.ReportMetric(float64(peakHeapAlloc)/(1<<20), "peak_heap_MiB")
		b.ReportMetric(float64(ms.Sys)/(1<<20), "runtime_sys_MiB")
		b.ReportMetric(elapsed.Seconds(), "wall_s")
		b.Logf("converted %.1f MiB in %s: steps=%d usage=%d peak_heap=%.1f MiB runtime_sys=%.1f MiB",
			float64(reader.written)/(1<<20), elapsed.Round(time.Millisecond), steps, usage,
			float64(peakHeapAlloc)/(1<<20), float64(ms.Sys)/(1<<20))
	}
}
