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

package musecode_test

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
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/musecode"
)

// syntheticMuseReader streams a synthetic Muse Code session.jsonl file of at
// least targetBytes without materializing the full transcript in memory.
type syntheticMuseReader struct {
	targetBytes int64
	written     int64
	turn        int
	seq         int
	phase       int // 0=metadata (once), 1=started, 2=resp_created+tool_call, 3=model_completed, 4=tool_result_batch
	buf         []byte
	pos         int
	padding     string
}

func newSyntheticMuseReader(targetBytes int64, smallLines bool) *syntheticMuseReader {
	pad := strings.Repeat("0123456789abcdef", 256) // ~4 KiB per tool output
	if smallLines {
		pad = "ok"
	}
	return &syntheticMuseReader{
		targetBytes: targetBytes,
		padding:     pad,
	}
}

func (r *syntheticMuseReader) Read(p []byte) (int, error) {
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

func (r *syntheticMuseReader) fillNextLine() {
	var line string
	ts := int64(1795888800000000) + int64(r.seq)*1000
	switch r.phase {
	case 0:
		r.seq++
		line = fmt.Sprintf(
			`{"schema_version":1,"id":"env-%010d","stream":{"kind":"session","id":"sess-bench-muse"},"sequence":%d,"recorded_at":%d,"payload_type":"runtime.session.metadata","payload_schema_version":1,"payload":{"kind":"metadata","record":{"workspace_root":"/workspace","model_id":"muse-spark-1.2","build":{"semver":"1.4.25-R9361.1"}}}}`+"\n",
			r.seq, r.seq, ts,
		)
		r.phase = 1
	case 1:
		r.turn++
		r.seq++
		line = fmt.Sprintf(
			`{"schema_version":1,"id":"env-%010d","stream":{"kind":"session","id":"sess-bench-muse"},"sequence":%d,"recorded_at":%d,"payload":{"kind":"run","run_id":"run-%08d","source_run_record_id":"sr-%010d","event":{"kind":"started","prompt":"Turn %d"}}}`+"\n",
			r.seq, r.seq, ts, r.turn, r.seq, r.turn,
		)
		r.phase = 2
	case 2:
		r.seq++
		s1 := r.seq
		r.seq++
		s2 := r.seq
		line = fmt.Sprintf(
			`{"schema_version":1,"id":"env-%010d","stream":{"kind":"session","id":"sess-bench-muse"},"sequence":%d,"recorded_at":%d,"payload":{"kind":"run","run_id":"run-%08d","source_run_record_id":"sr-%010d","event":{"kind":"model_response_created","response_id":"resp-%08d"}}}`+"\n"+
				`{"schema_version":1,"id":"env-%010d","stream":{"kind":"session","id":"sess-bench-muse"},"sequence":%d,"recorded_at":%d,"payload":{"kind":"run","run_id":"run-%08d","source_run_record_id":"sr-%010d","event":{"kind":"assistant_tool_calls_committed","response_id":"resp-%08d","tool_calls":[{"call_id":"call-%08d","name":"shell","args":"{\"cmd\":\"echo %d\"}"}]}}}`+"\n",
			s1, s1, ts, r.turn, s1, r.turn,
			s2, s2, ts+100, r.turn, s2, r.turn, r.turn, r.turn,
		)
		r.phase = 3
	case 3:
		r.seq++
		line = fmt.Sprintf(
			`{"schema_version":1,"id":"env-%010d","stream":{"kind":"session","id":"sess-bench-muse"},"sequence":%d,"recorded_at":%d,"payload":{"kind":"run","run_id":"run-%08d","source_run_record_id":"sr-%010d","event":{"kind":"model_completed","response_id":"resp-%08d","model":"muse-spark-1.2","usage":{"input_tokens":1500,"cache_read_tokens":1000,"cache_write_tokens":0,"output_tokens":45,"reasoning_tokens":5,"cost_usd":0.001}}}}`+"\n",
			r.seq, r.seq, ts, r.turn, r.seq, r.turn,
		)
		r.phase = 4
	case 4:
		r.seq++
		line = fmt.Sprintf(
			`{"schema_version":1,"id":"env-%010d","stream":{"kind":"session","id":"sess-bench-muse"},"sequence":%d,"recorded_at":%d,"payload":{"kind":"run","run_id":"run-%08d","source_run_record_id":"sr-%010d","event":{"kind":"tool_result_batch_committed","results":[{"tool_call_id":"call-%08d","text":"%s"}]}}}`+"\n",
			r.seq, r.seq, ts, r.turn, r.seq, r.turn, r.padding,
		)
		r.phase = 1
	}
	r.buf = []byte(line)
	r.pos = 0
}

// TestMuseCodeConverter_MemorySlope proves O(requests) memory on dense
// small-line input at two sizes (25 MiB and 100 MiB) using
// kittest.CheckMemorySlope.
func TestMuseCodeConverter_MemorySlope(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping memory slope test in -short mode")
	}
	kittest.CheckMemorySlope(t, musecode.New(), func(targetBytes int64) convert.Input {
		return convert.Input{
			Files: []convert.File{{
				NativeRelativePath: ".local/share/muse/sessions/2026/11/29/sess-bench-muse/session.jsonl",
				Generation:         0,
				Reader:             newSyntheticMuseReader(targetBytes, true),
			}},
		}
	}, kittest.MemorySlopeConfig{
		SmallBytes: 25 << 20,
		LargeBytes: 100 << 20,
	})
}

// TestMuseCodeConverter_200MBBenchmark streams a >= 200 MB synthetic Muse Code
// session through the converter and logs wall time, throughput, Go peak
// HeapAlloc, and OS peak RSS.
func TestMuseCodeConverter_200MBBenchmark(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 200 MB benchmark in -short mode")
	}
	const targetBytes = 200 << 20
	r := newSyntheticMuseReader(targetBytes, false)

	var (
		usageCount int
		stepCount  int
		metaCount  int
		peakHeap   uint64
	)
	start := time.Now()
	err := musecode.New().Convert(context.Background(), convert.Input{
		Files: []convert.File{{
			NativeRelativePath: ".local/share/muse/sessions/2026/11/29/sess-bench-muse/session.jsonl",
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
		if (usageCount+stepCount)%10000 == 0 {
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
		t.Fatalf("Convert(200MB): %v", err)
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	if ms.HeapAlloc > peakHeap {
		peakHeap = ms.HeapAlloc
	}
	mb := float64(r.written) / (1 << 20)
	throughput := mb / elapsed.Seconds()
	peakRSSMiB := osPeakRSSMiB()

	t.Logf("200MB muse-code benchmark: raw=%.1f MiB turns=%d usage=%d steps=%d metas=%d wall=%s throughput=%.1f MiB/s peak_heap=%.1f MiB os_peak_rss=%.1f MiB",
		mb, r.turn, usageCount, stepCount, metaCount, elapsed.Round(time.Millisecond), throughput, float64(peakHeap)/(1<<20), peakRSSMiB)

	if usageCount != r.turn {
		t.Fatalf("usageCount=%d, want %d", usageCount, r.turn)
	}
	if metaCount != 1 {
		t.Fatalf("metaCount=%d, want 1", metaCount)
	}
}
