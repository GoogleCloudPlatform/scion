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

package geminicli_test

import (
	"context"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/geminicli"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit/kittest"
)

// syntheticGeminiReader streams a synthetic Gemini CLI JSONL session of at
// least targetBytes without materializing the full transcript in memory,
// using the real 0.71.1 per-call line sequence (user -> $set -> gemini ->
// $set -> gemini upsert scheduled toolCalls -> gemini upsert completed
// toolCalls -> user functionResponse -> $set).
type syntheticGeminiReader struct {
	targetBytes int64
	written     int64
	turn        int
	phase       int // 0=header (once), 1..8=real per-call sequence
	buf         []byte
	pos         int
	padding     string
}

func newSyntheticGeminiReader(targetBytes int64, smallLines bool) *syntheticGeminiReader {
	pad := strings.Repeat("0123456789abcdef", 256) // ~4 KiB per response
	if smallLines {
		pad = "ok" // compact lines, dense API calls with real upsert shape
	}
	return &syntheticGeminiReader{
		targetBytes: targetBytes,
		padding:     pad,
	}
}

func (r *syntheticGeminiReader) Read(p []byte) (int, error) {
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

func (r *syntheticGeminiReader) fillNextLine() {
	var line string
	switch r.phase {
	case 0:
		line = `{"sessionId":"sess-bench-gemini","projectHash":"benchhash","startTime":"2026-11-29T18:00:00Z","lastUpdated":"2026-11-29T18:00:00Z","kind":"main"}` + "\n"
		r.phase = 1
	case 1:
		r.turn++
		line = fmt.Sprintf(
			`{"id":"u-%08d","timestamp":"2026-11-29T18:00:01Z","type":"user","content":[{"text":"Turn %d"}]}`+"\n",
			r.turn, r.turn,
		)
		r.phase = 2
	case 2:
		line = `{"$set":{"lastUpdated":"2026-11-29T18:00:01.05Z"}}` + "\n"
		r.phase = 3
	case 3:
		line = fmt.Sprintf(
			`{"id":"g-%08d","timestamp":"2026-11-29T18:00:02Z","type":"gemini","content":"%s","tokens":{"input":1500,"output":45,"cached":1000,"thoughts":5,"tool":10,"total":1560},"model":"gemini-2.5-pro"}`+"\n",
			r.turn, r.padding,
		)
		r.phase = 4
	case 4:
		line = `{"$set":{"lastUpdated":"2026-11-29T18:00:02.05Z"}}` + "\n"
		r.phase = 5
	case 5:
		line = fmt.Sprintf(
			`{"id":"g-%08d","timestamp":"2026-11-29T18:00:02Z","type":"gemini","content":"%s","toolCalls":[{"id":"tc-%08d","name":"run_shell_command","args":{"command":"echo %d"},"status":"scheduled","timestamp":"2026-11-29T18:00:02.1Z"}],"tokens":{"input":1500,"output":45,"cached":1000,"thoughts":5,"tool":10,"total":1560},"model":"gemini-2.5-pro"}`+"\n",
			r.turn, r.padding, r.turn, r.turn,
		)
		r.phase = 6
	case 6:
		line = fmt.Sprintf(
			`{"id":"g-%08d","timestamp":"2026-11-29T18:00:02Z","type":"gemini","content":"%s","toolCalls":[{"id":"tc-%08d","name":"run_shell_command","args":{"command":"echo %d"},"status":"success","result":[{"functionResponse":{"id":"tc-%08d","name":"run_shell_command","response":{"output":"ok"}}}],"resultDisplay":"ok","timestamp":"2026-11-29T18:00:02.1Z"}],"tokens":{"input":1500,"output":45,"cached":1000,"thoughts":5,"tool":10,"total":1560},"model":"gemini-2.5-pro"}`+"\n",
			r.turn, r.padding, r.turn, r.turn, r.turn,
		)
		r.phase = 7
	case 7:
		line = fmt.Sprintf(
			`{"id":"ufr-%08d","timestamp":"2026-11-29T18:00:02.5Z","type":"user","content":[{"functionResponse":{"id":"tc-%08d","name":"run_shell_command","response":{"output":"ok"}}}]}`+"\n",
			r.turn, r.turn,
		)
		r.phase = 8
	case 8:
		line = `{"$set":{"lastUpdated":"2026-11-29T18:00:02.55Z"}}` + "\n"
		r.phase = 1
	}
	r.buf = []byte(line)
	r.pos = 0
}

// TestGeminiCLIConverter_MemorySlope proves O(requests) memory on dense
// small-line input at two sizes (25 MiB and 100 MiB) using
// kittest.CheckMemorySlope.
func TestGeminiCLIConverter_MemorySlope(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping memory slope test in -short mode")
	}
	kittest.CheckMemorySlope(t, geminicli.New(), func(targetBytes int64) convert.Input {
		return convert.Input{
			HarnessVersion: "0.71.1",
			Files: []convert.File{{
				NativeRelativePath: ".gemini/tmp/workspace/chats/session-slope.jsonl",
				Generation:         0,
				Reader:             newSyntheticGeminiReader(targetBytes, true),
			}},
		}
	}, kittest.MemorySlopeConfig{
		SmallBytes: 25 << 20,
		LargeBytes: 100 << 20,
	})
}

// BenchmarkGeminiCLIConverter_200MB streams a >= 200 MB synthetic Gemini CLI
// session through the converter and reports wall time, Go live heap, and OS
// peak RSS.
func BenchmarkGeminiCLIConverter_200MB(b *testing.B) {
	const targetBytes = 200 * 1024 * 1024 // 200 MiB
	conv := geminicli.New()

	for i := 0; i < b.N; i++ {
		runtime.GC()
		start := time.Now()
		var usageCount, stepCount, metaCount int
		var peakHeap uint64
		reader := newSyntheticGeminiReader(targetBytes, false)
		err := conv.Convert(context.Background(), convert.Input{
			HarnessVersion: "0.71.1",
			Files: []convert.File{{
				NativeRelativePath: ".gemini/tmp/workspace/chats/session-200mb.jsonl",
				Generation:         0,
				Reader:             reader,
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
			if (usageCount+stepCount)%10000 == 0 {
				var ms runtime.MemStats
				runtime.ReadMemStats(&ms)
				if ms.HeapAlloc > peakHeap {
					peakHeap = ms.HeapAlloc
				}
			}
			return nil
		})
		if err != nil {
			b.Fatalf("Convert failed: %v", err)
		}
		wall := time.Since(start)
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		if ms.HeapAlloc > peakHeap {
			peakHeap = ms.HeapAlloc
		}
		b.ReportMetric(float64(reader.written)/(1024*1024), "input_MiB")
		b.ReportMetric(float64(peakHeap)/(1024*1024), "peak_heap_MiB")
		b.ReportMetric(osPeakRSSMiB(), "os_peak_rss_MiB")
		b.ReportMetric(wall.Seconds(), "wall_s")
		b.Logf("200MB benchmark: input=%.1f MiB wall=%v usage=%d steps=%d metas=%d peak_heap=%.1f MiB os_peak_rss=%.1f MiB",
			float64(reader.written)/(1024*1024), wall, usageCount, stepCount, metaCount,
			float64(peakHeap)/(1024*1024), osPeakRSSMiB())
	}
}
