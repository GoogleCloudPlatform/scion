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

package codex_test

import (
	"context"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/codex"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit/kittest"
)

// syntheticCodexReader streams a synthetic Codex CLI rollout JSONL file of at
// least targetBytes without materializing the full transcript in memory.
type syntheticCodexReader struct {
	targetBytes int64
	written     int64
	turn        int
	phase       int // 0=header (once), 1=user, 2=assistant+tool_call, 3=token_usage_record, 4=tool_output+token_count
	buf         []byte
	pos         int
	padding     string
}

func newSyntheticCodexReader(targetBytes int64, smallLines bool) *syntheticCodexReader {
	pad := strings.Repeat("0123456789abcdef", 256) // ~4 KiB per tool output
	if smallLines {
		pad = "ok" // compact lines (~200-300 B per line, dense API calls)
	}
	return &syntheticCodexReader{
		targetBytes: targetBytes,
		padding:     pad,
	}
}

func (r *syntheticCodexReader) Read(p []byte) (int, error) {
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

func (r *syntheticCodexReader) fillNextLine() {
	var line string
	switch r.phase {
	case 0:
		line = `{"timestamp":"2026-11-29T18:00:00Z","type":"session_meta","ordinal":0,"payload":{"id":"sess-bench-codex","cli_version":"0.172.0","source":"cli"}}` + "\n" +
			`{"timestamp":"2026-11-29T18:00:00.1Z","type":"turn_context","ordinal":1,"payload":{"turn_id":"t0","model":"gpt-5.1-codex"}}` + "\n"
		r.phase = 1
	case 1:
		r.turn++
		line = fmt.Sprintf(
			`{"timestamp":"2026-11-29T18:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Turn %d"}]}}`+"\n",
			r.turn,
		)
		r.phase = 2
	case 2:
		line = fmt.Sprintf(
			`{"timestamp":"2026-11-29T18:00:02Z","type":"response_item","payload":{"type":"custom_tool_call","call_id":"call_%08d","name":"exec","input":"echo %d"}}`+"\n",
			r.turn, r.turn,
		)
		r.phase = 3
	case 3:
		line = fmt.Sprintf(
			`{"timestamp":"2026-11-29T18:00:02.5Z","type":"token_usage_record","payload":{"thread_id":"sess-bench-codex","response_id":"resp_%016d","usage":{"input_tokens":1500,"cached_input_tokens":1000,"cache_write_input_tokens":0,"output_tokens":45,"reasoning_output_tokens":5,"total_tokens":1545}}}`+"\n",
			r.turn,
		)
		r.phase = 4
	case 4:
		line = fmt.Sprintf(
			`{"timestamp":"2026-11-29T18:00:03Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"call_%08d","output":[{"type":"input_text","text":"%s"}]}}`+"\n",
			r.turn, r.padding,
		)
		r.phase = 1
	}
	r.buf = []byte(line)
	r.pos = 0
}

// TestCodexConverter_MemorySlope proves O(requests) memory on dense small-line
// input at two sizes (25 MiB and 100 MiB) using kittest.CheckMemorySlope.
func TestCodexConverter_MemorySlope(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping memory slope test in -short mode")
	}
	kittest.CheckMemorySlope(t, codex.New(), func(targetBytes int64) convert.Input {
		return convert.Input{
			Files: []convert.File{{
				NativeRelativePath: ".codex/sessions/2026/11/29/rollout-slope.jsonl",
				Generation:         0,
				Reader:             newSyntheticCodexReader(targetBytes, true),
			}},
		}
	}, kittest.MemorySlopeConfig{
		SmallBytes: 25 << 20,
		LargeBytes: 100 << 20,
	})
}

// TestCodexConverter_200MBBenchmark streams a >= 200 MB synthetic Codex rollout
// through the converter and logs wall time, throughput, Go peak HeapAlloc, and
// OS peak RSS.
func TestCodexConverter_200MBBenchmark(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 200 MB benchmark in -short mode")
	}
	const targetBytes = 200 << 20
	r := newSyntheticCodexReader(targetBytes, false)

	var (
		usageCount int
		stepCount  int
		metaCount  int
		peakHeap   uint64
	)
	start := time.Now()
	err := codex.New().Convert(context.Background(), convert.Input{
		Files: []convert.File{{
			NativeRelativePath: ".codex/sessions/2026/11/29/rollout-bench-200mb.jsonl",
			Generation:         0,
			Reader:             r,
		}},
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
	if usageCount == 0 || stepCount == 0 || metaCount != 1 {
		t.Fatalf("unexpected record counts: usage=%d steps=%d meta=%d", usageCount, stepCount, metaCount)
	}

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	if ms.HeapAlloc > peakHeap {
		peakHeap = ms.HeapAlloc
	}
	osRSS := osPeakRSSMiB()
	mb := float64(r.written) / (1 << 20)
	t.Logf("200MB benchmark: input=%.1f MiB wall=%v throughput=%.1f MiB/s usage=%d steps=%d peak_heap=%.1f MiB os_peak_rss=%.1f MiB",
		mb, elapsed, mb/elapsed.Seconds(), usageCount, stepCount, float64(peakHeap)/(1<<20), osRSS)
}
