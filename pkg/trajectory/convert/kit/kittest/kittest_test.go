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

package kittest_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit/kittest"
)

// miniConverter is a tiny kit-backed converter used to exercise kittest.
type miniConverter struct{}

func (*miniConverter) Harness() string       { return "claude" }
func (*miniConverter) ParserVersion() string { return "claude-1" }

func (m *miniConverter) Convert(ctx context.Context, in convert.Input, emit func(convert.Record) error) error {
	em, err := kit.NewEmitter(kit.Config{
		Harness:       m.Harness(),
		ParserVersion: m.ParserVersion(),
		AgentName:     "claude-code",
	}, emit)
	if err != nil {
		return err
	}
	for _, f := range kit.SortFiles(in.Files) {
		if f.Reader == nil {
			continue
		}
		sc := bufio.NewScanner(f.Reader)
		sess := em.Sessions().Ensure("sess-mini", f.NativeRelativePath, false, "", "")
		lineNo := 0
		for sc.Scan() {
			lineNo++
			text := strings.TrimSpace(sc.Text())
			if text == "" {
				continue
			}
			inTok := int64(10)
			outTok := int64(5)
			if err := em.EmitUsage(telemetrycontract.UsageRecordInput{
				SessionID:       sess.SessionID,
				DedupeKey:       kit.BuildDedupeKey(m.Harness(), f.NativeRelativePath, fmt.Sprintf("%d", f.Generation), fmt.Sprintf("%d", lineNo)),
				EventTS:         "2026-11-28T10:00:00Z",
				Model:           "claude-sonnet-4-6",
				ModelSource:     telemetrycontract.ModelSourceEvent,
				Status:          telemetrycontract.UsageRecordStatusOK,
				Calls:           1,
				Input:           &inTok,
				Output:          &outTok,
				InputDerivation: telemetrycontract.InputDerivationReported,
				TokenStatus:     telemetrycontract.TokenStatusReported,
			}); err != nil {
				return err
			}
			calls := 1
			if err := em.EmitStep(sess.SessionID, &atifv18.Step{
				StepID:       em.Sessions().NextStepID(sess.SessionID),
				Source:       "agent",
				Message:      atifv18.TextMessage(text),
				LLMCallCount: &calls,
			}); err != nil {
				return err
			}
		}
		if err := sc.Err(); err != nil {
			return err
		}
	}
	return em.EmitAllSessionMeta("1.0.0", nil)
}

type repeatingLineReader struct {
	target int64
	read   int64
	buf    []byte
	pos    int
}

func (r *repeatingLineReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.buf) {
		if r.read >= r.target {
			return 0, io.EOF
		}
		r.buf = []byte("hello-world-line\n")
		r.pos = 0
	}
	n := copy(p, r.buf[r.pos:])
	r.pos += n
	r.read += int64(n)
	return n, nil
}

func TestCheckConformanceAndFuzzInvariants(t *testing.T) {
	conv := &miniConverter{}
	makeIn := func() convert.Input {
		return convert.Input{
			Files: []convert.File{
				{
					NativeRelativePath: ".claude/projects/-w/a.jsonl",
					Generation:         0,
					Reader:             strings.NewReader("one\ntwo\n"),
				},
				{
					NativeRelativePath: ".claude/projects/-w/a.jsonl",
					Generation:         1,
					Reader:             strings.NewReader("three\n"),
				},
			},
		}
	}
	res := kittest.CheckConformance(t, conv, makeIn, nil)
	if len(res.Usage) != 3 || len(res.Steps) != 3 || len(res.Metas) != 1 {
		t.Fatalf("unexpected counts: usage=%d steps=%d metas=%d", len(res.Usage), len(res.Steps), len(res.Metas))
	}
	lines := kittest.CheckFuzzInvariants(t, conv, makeIn)
	if len(lines) != 7 {
		t.Fatalf("CheckFuzzInvariants lines = %d, want 7", len(lines))
	}
}

func TestCheckMemorySlope(t *testing.T) {
	conv := &miniConverter{}
	res := kittest.CheckMemorySlope(t, conv, func(targetBytes int64) convert.Input {
		return convert.Input{
			Files: []convert.File{
				{
					NativeRelativePath: ".claude/projects/-w/slope.jsonl",
					Generation:         0,
					Reader:             &repeatingLineReader{target: targetBytes},
				},
			},
		}
	}, kittest.MemorySlopeConfig{
		SmallBytes:       64 << 10,
		LargeBytes:       256 << 10,
		SampleEverySteps: 2000,
	})
	if res.LargeUsage <= res.SmallUsage {
		t.Fatalf("expected usage growth, got %d -> %d", res.SmallUsage, res.LargeUsage)
	}
}
