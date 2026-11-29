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
	"runtime"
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

// spyTB captures Fatalf/Fatal/Errorf calls from kittest in a separate goroutine
// so negative tests can assert that kittest rejects broken converters.
type spyTB struct {
	testing.TB
	failed  bool
	message string
}

func (s *spyTB) Helper() {}
func (s *spyTB) Logf(string, ...any) {
}
func (s *spyTB) Errorf(format string, args ...any) {
	s.failed = true
	s.message = fmt.Sprintf(format, args...)
}
func (s *spyTB) Fatal(args ...any) {
	s.failed = true
	s.message = fmt.Sprint(args...)
	runtime.Goexit()
}
func (s *spyTB) Fatalf(format string, args ...any) {
	s.failed = true
	s.message = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

func expectKitTestFailure(t *testing.T, wantSubstr string, fn func(tb testing.TB)) {
	t.Helper()
	spy := &spyTB{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(spy)
	}()
	<-done
	if !spy.failed {
		t.Fatalf("expected kittest to fail with %q, but it passed", wantSubstr)
	}
	if wantSubstr != "" && !strings.Contains(spy.message, wantSubstr) {
		t.Fatalf("kittest failed with %q, want substring %q", spy.message, wantSubstr)
	}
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
		SmallBytes:         64 << 10,
		LargeBytes:         256 << 10,
		SampleEveryRecords: 2000,
	})
	if res.LargeUsage <= res.SmallUsage {
		t.Fatalf("expected usage growth, got %d -> %d", res.SmallUsage, res.LargeUsage)
	}
}

// --- Negative tests: deliberately broken converters that kittest must reject ---

type emptyConverter struct{}

func (*emptyConverter) Harness() string       { return "claude" }
func (*emptyConverter) ParserVersion() string { return "claude-1" }
func (*emptyConverter) Convert(context.Context, convert.Input, func(convert.Record) error) error {
	return nil
}

type orphanUsageConverter struct{}

func (*orphanUsageConverter) Harness() string       { return "claude" }
func (*orphanUsageConverter) ParserVersion() string { return "claude-1" }
func (*orphanUsageConverter) Convert(_ context.Context, _ convert.Input, emit func(convert.Record) error) error {
	inTok := int64(10)
	return emit(convert.Record{
		Type: convert.RecordTypeUsage,
		Usage: &telemetrycontract.UsageRecordInput{
			SessionID:   "orphan-session",
			DedupeKey:   "claude:orphan:1",
			EventTS:     "2026-11-28T10:00:00Z",
			Model:       "claude-sonnet-4-6",
			Status:      telemetrycontract.UsageRecordStatusOK,
			Calls:       1,
			Input:       &inTok,
			TokenStatus: telemetrycontract.TokenStatusReported,
		},
	})
}

type perFileMetaThroughKitConverter struct{}

func (*perFileMetaThroughKitConverter) Harness() string       { return "claude" }
func (*perFileMetaThroughKitConverter) ParserVersion() string { return "claude-1" }
func (c *perFileMetaThroughKitConverter) Convert(_ context.Context, in convert.Input, emit func(convert.Record) error) error {
	em, err := kit.NewEmitter(kit.Config{
		Harness:       c.Harness(),
		ParserVersion: c.ParserVersion(),
		AgentName:     "claude-code",
	}, emit)
	if err != nil {
		return err
	}
	for _, f := range kit.SortFiles(in.Files) {
		sess := em.Sessions().Ensure("shared-sess", f.NativeRelativePath, false, "", "")
		meta := kit.BuildSessionMeta(sess, "claude-code", c.ParserVersion(), "1.0.0", nil)
		if err := em.EmitSessionMeta(meta); err != nil {
			return err
		}
	}
	return nil
}

type leakyUsageOnlyConverter struct{}

func (*leakyUsageOnlyConverter) Harness() string       { return "claude" }
func (*leakyUsageOnlyConverter) ParserVersion() string { return "claude-1" }
func (c *leakyUsageOnlyConverter) Convert(_ context.Context, in convert.Input, emit func(convert.Record) error) error {
	em, err := kit.NewEmitter(kit.Config{
		Harness:       c.Harness(),
		ParserVersion: c.ParserVersion(),
		AgentName:     "claude-code",
	}, emit)
	if err != nil {
		return err
	}
	sess := em.Sessions().Ensure("leaky-sess", ".claude/projects/-w/leaky.jsonl", false, "", "")
	// Retain 2 KiB per request inside Convert without emitting any ATIF steps.
	var retained [][]byte
	for _, f := range in.Files {
		sc := bufio.NewScanner(f.Reader)
		i := 0
		for sc.Scan() {
			i++
			blob := make([]byte, 2048)
			blob[0] = byte(i)
			retained = append(retained, blob)
			inTok := int64(10)
			if err := em.EmitUsage(telemetrycontract.UsageRecordInput{
				SessionID:   sess.SessionID,
				DedupeKey:   fmt.Sprintf("claude:leaky:%d", i),
				EventTS:     "2026-11-28T10:00:00Z",
				Model:       "claude-sonnet-4-6",
				Status:      telemetrycontract.UsageRecordStatusOK,
				Calls:       1,
				Input:       &inTok,
				TokenStatus: telemetrycontract.TokenStatusReported,
			}); err != nil {
				return err
			}
		}
	}
	runtime.KeepAlive(retained)
	return em.EmitAllSessionMeta("1.0.0", nil)
}

func TestCheckConformance_RejectsBrokenConverters(t *testing.T) {
	makeTwoFiles := func() convert.Input {
		return convert.Input{
			Files: []convert.File{
				{NativeRelativePath: ".claude/projects/-w/a.jsonl", Generation: 0, Reader: strings.NewReader("x\n")},
				{NativeRelativePath: ".claude/projects/-w/a.jsonl", Generation: 1, Reader: strings.NewReader("y\n")},
			},
		}
	}

	t.Run("empty_output_rejected_by_default", func(t *testing.T) {
		expectKitTestFailure(t, "emitted 0 records", func(tb testing.TB) {
			kittest.CheckConformance(tb, &emptyConverter{}, makeTwoFiles, nil)
		})
	})

	t.Run("empty_output_allowed_when_opted_in", func(t *testing.T) {
		kittest.CheckConformance(t, &emptyConverter{}, makeTwoFiles, &kittest.ConformanceOptions{AllowEmpty: true})
	})

	t.Run("orphan_usage_without_session_meta_rejected", func(t *testing.T) {
		expectKitTestFailure(t, "without a session_meta", func(tb testing.TB) {
			kittest.CheckConformance(tb, &orphanUsageConverter{}, makeTwoFiles, nil)
		})
	})

	t.Run("per_file_session_meta_through_kit_rejected", func(t *testing.T) {
		expectKitTestFailure(t, "duplicate session_meta", func(tb testing.TB) {
			kittest.CheckConformance(tb, &perFileMetaThroughKitConverter{}, makeTwoFiles, nil)
		})
	})
}

func TestCheckMemorySlope_RejectsLeakyUsageOnlyConverter(t *testing.T) {
	expectKitTestFailure(t, "per-request heap slope", func(tb testing.TB) {
		kittest.CheckMemorySlope(tb, &leakyUsageOnlyConverter{}, func(targetBytes int64) convert.Input {
			return convert.Input{
				Files: []convert.File{
					{
						NativeRelativePath: ".claude/projects/-w/leaky.jsonl",
						Generation:         0,
						Reader:             &repeatingLineReader{target: targetBytes},
					},
				},
			}
		}, kittest.MemorySlopeConfig{
			SmallBytes:         64 << 10,
			LargeBytes:         256 << 10,
			SampleEveryRecords: 1000,
			MaxBytesPerRequest: 256.0,
		})
	})
}
