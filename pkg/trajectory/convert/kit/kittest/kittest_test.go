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
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit/kittest"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convjob/stream"
)

// miniConverter is a tiny kit-backed converter used to exercise kittest.
type miniConverter struct{}

func (*miniConverter) Harness() string           { return "claude" }
func (*miniConverter) ParserVersion() string     { return "claude-1" }
func (*miniConverter) ATIFSchemaVersion() string { return telemetrycontract.ATIFSchemaVersionV18 }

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

func (s *spyTB) Helper()             {}
func (s *spyTB) Logf(string, ...any) {}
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

// --- Systematic negative tests: one deliberately broken converter per contract rule ---

type fnConverter struct {
	fn func(ctx context.Context, in convert.Input, emit func(convert.Record) error) error
}

func (*fnConverter) Harness() string           { return "claude" }
func (*fnConverter) ParserVersion() string     { return "claude-1" }
func (*fnConverter) ATIFSchemaVersion() string { return telemetrycontract.ATIFSchemaVersionV18 }
func (c *fnConverter) Convert(ctx context.Context, in convert.Input, emit func(convert.Record) error) error {
	return c.fn(ctx, in, emit)
}

func validMeta(sid string, stats map[string]any) convert.Record {
	return convert.Record{
		Type: convert.RecordTypeSessionMeta,
		SessionMeta: &convert.SessionMeta{
			SessionID:          sid,
			NativeRelativePath: ".claude/projects/-w/" + sid + ".jsonl",
			Agent:              atifv18.Agent{Name: "claude-code", Version: "2.1.296"},
			Stats:              stats,
		},
	}
}

func validUsage(sid, key string) convert.Record {
	inTok := int64(10)
	return convert.Record{
		Type: convert.RecordTypeUsage,
		Usage: &telemetrycontract.UsageRecordInput{
			SessionID:   sid,
			DedupeKey:   key,
			EventTS:     "2026-11-28T10:00:00Z",
			Model:       "claude-sonnet-4-6",
			Status:      telemetrycontract.UsageRecordStatusOK,
			Calls:       1,
			Input:       &inTok,
			TokenStatus: telemetrycontract.TokenStatusReported,
		},
	}
}

func validStep(sid string, stepID int, msg string) convert.Record {
	calls := 1
	return convert.Record{
		Type:      convert.RecordTypeATIFStep,
		SessionID: sid,
		ATIFStep: &atifv18.Step{
			StepID:       stepID,
			Source:       "agent",
			Message:      atifv18.TextMessage(msg),
			LLMCallCount: &calls,
		},
	}
}

// TestCheckConformance_RejectsEveryContractViolation maps each converter output
// rule in contract v1 §2/§3 and contract-v3 §E/§F to a deliberately broken
// converter and asserts that kittest rejects it.
func TestCheckConformance_RejectsEveryContractViolation(t *testing.T) {
	makeTwoFiles := func() convert.Input {
		return convert.Input{
			Files: []convert.File{
				{NativeRelativePath: ".claude/projects/-w/a.jsonl", Generation: 0, Reader: strings.NewReader("x\n")},
				{NativeRelativePath: ".claude/projects/-w/a.jsonl", Generation: 1, Reader: strings.NewReader("y\n")},
			},
		}
	}

	var nondetCounter atomic.Int64

	cases := []struct {
		name       string
		opts       *kittest.ConformanceOptions
		wantSubstr string
		conv       convert.Converter
	}{
		{
			name:       "rule1_line_exceeds_1MiB",
			wantSubstr: "exceeds",
			conv: &fnConverter{fn: func(_ context.Context, _ convert.Input, emit func(convert.Record) error) error {
				if err := emit(validStep("s1", 1, strings.Repeat("x", telemetrycontract.MaxNormalizerLineBytes+100))); err != nil {
					return err
				}
				return emit(validMeta("s1", nil))
			}},
		},
		{
			name:       "rule2_unknown_record_type",
			wantSubstr: "unknown converter record type",
			conv: &fnConverter{fn: func(_ context.Context, _ convert.Input, emit func(convert.Record) error) error {
				return emit(convert.Record{Type: "bogus"})
			}},
		},
		{
			name:       "rule3_invalid_usage_bad_dedupe_prefix",
			wantSubstr: "dropped",
			conv: &fnConverter{fn: func(_ context.Context, _ convert.Input, emit func(convert.Record) error) error {
				if err := emit(validUsage("s1", "wrongprefix:1")); err != nil {
					return err
				}
				return emit(validMeta("s1", nil))
			}},
		},
		{
			name:       "rule4_duplicate_dedupe_key_run_wide",
			wantSubstr: "duplicate dedupe_key",
			conv: &fnConverter{fn: func(_ context.Context, _ convert.Input, emit func(convert.Record) error) error {
				if err := emit(validUsage("s1", "claude:dup:1")); err != nil {
					return err
				}
				if err := emit(validUsage("s1", "claude:dup:1")); err != nil {
					return err
				}
				return emit(validMeta("s1", nil))
			}},
		},
		{
			name:       "rule5a_non_monotonic_atif_step_id",
			wantSubstr: "dropped",
			conv: &fnConverter{fn: func(_ context.Context, _ convert.Input, emit func(convert.Record) error) error {
				if err := emit(validStep("s1", 1, "a")); err != nil {
					return err
				}
				if err := emit(validStep("s1", 1, "b")); err != nil {
					return err
				}
				return emit(validMeta("s1", nil))
			}},
		},
		{
			name:       "rule5b_atif_step_id_gap_1_then_3",
			wantSubstr: "not sequential",
			conv: &fnConverter{fn: func(_ context.Context, _ convert.Input, emit func(convert.Record) error) error {
				if err := emit(validStep("s1", 1, "a")); err != nil {
					return err
				}
				if err := emit(validStep("s1", 3, "b")); err != nil {
					return err
				}
				return emit(validMeta("s1", nil))
			}},
		},
		{
			name:       "rule5c_atif_step_id_starts_at_5",
			wantSubstr: "not sequential",
			conv: &fnConverter{fn: func(_ context.Context, _ convert.Input, emit func(convert.Record) error) error {
				if err := emit(validStep("s1", 5, "a")); err != nil {
					return err
				}
				return emit(validMeta("s1", nil))
			}},
		},
		{
			name:       "rule5d_invalid_atif_schema_disallowed_extra_scion",
			wantSubstr: "dropped",
			conv: &fnConverter{fn: func(_ context.Context, _ convert.Input, emit func(convert.Record) error) error {
				rec := validStep("s1", 1, "a")
				rec.ATIFStep.Extra = map[string]any{"scion": map[string]any{"forbidden": "x"}}
				if err := emit(rec); err != nil {
					return err
				}
				return emit(validMeta("s1", nil))
			}},
		},
		{
			name:       "rule6_invalid_session_meta_path",
			wantSubstr: "invalid session_meta",
			conv: &fnConverter{fn: func(_ context.Context, _ convert.Input, emit func(convert.Record) error) error {
				return emit(convert.Record{
					Type: convert.RecordTypeSessionMeta,
					SessionMeta: &convert.SessionMeta{
						SessionID:          "s1",
						NativeRelativePath: "outside/allowlist.txt",
						Agent:              atifv18.Agent{Name: "claude-code", Version: "2.1.296"},
					},
				})
			}},
		},
		{
			name:       "rule7a_parse_error_non_object",
			wantSubstr: "invalid stats.parse_error",
			conv: &fnConverter{fn: func(_ context.Context, _ convert.Input, emit func(convert.Record) error) error {
				return emit(validMeta("s1", map[string]any{"parse_error": 5}))
			}},
		},
		{
			name:       "rule7b_parse_error_count_zero",
			wantSubstr: "invalid stats.parse_error",
			conv: &fnConverter{fn: func(_ context.Context, _ convert.Input, emit func(convert.Record) error) error {
				return emit(validMeta("s1", map[string]any{
					"parse_error": map[string]any{"count": 0, "first_error": "oops"},
				}))
			}},
		},
		{
			name:       "rule7c_parse_error_first_error_exceeds_256_runes",
			wantSubstr: "invalid stats.parse_error",
			conv: &fnConverter{fn: func(_ context.Context, _ convert.Input, emit func(convert.Record) error) error {
				return emit(validMeta("s1", map[string]any{
					"parse_error": map[string]any{"count": 1, "first_error": strings.Repeat("x", 300)},
				}))
			}},
		},
		{
			name:       "rule7d_parse_error_extra_key",
			wantSubstr: "invalid stats.parse_error",
			conv: &fnConverter{fn: func(_ context.Context, _ convert.Input, emit func(convert.Record) error) error {
				return emit(validMeta("s1", map[string]any{
					"parse_error": map[string]any{"count": 1, "first_error": "e", "extra": "bad"},
				}))
			}},
		},
		{
			name:       "rule8a_empty_session_id_on_usage",
			wantSubstr: "empty session_id",
			conv: &fnConverter{fn: func(_ context.Context, _ convert.Input, emit func(convert.Record) error) error {
				if err := emit(validUsage("", "claude:u:1")); err != nil {
					return err
				}
				return emit(validMeta("unknown", nil))
			}},
		},
		{
			name:       "rule8b_oversized_session_id_exceeds_256",
			wantSubstr: "exceeds 256 bytes",
			conv: &fnConverter{fn: func(_ context.Context, _ convert.Input, emit func(convert.Record) error) error {
				longSID := strings.Repeat("s", 300)
				return emit(convert.Record{
					Type: convert.RecordTypeSessionMeta,
					SessionMeta: &convert.SessionMeta{
						SessionID:          longSID,
						NativeRelativePath: ".claude/projects/-w/s.jsonl",
						Agent:              atifv18.Agent{Name: "claude-code", Version: "2.1.296"},
					},
				})
			}},
		},
		{
			name:       "rule9a_orphan_step_without_session_meta",
			wantSubstr: "without a session_meta",
			conv: &fnConverter{fn: func(_ context.Context, _ convert.Input, emit func(convert.Record) error) error {
				return emit(validStep("orphan-step", 1, "hi"))
			}},
		},
		{
			name:       "rule9b_orphan_usage_without_session_meta",
			wantSubstr: "without a session_meta",
			conv: &fnConverter{fn: func(_ context.Context, _ convert.Input, emit func(convert.Record) error) error {
				return emit(validUsage("orphan-usage", "claude:orphan:1"))
			}},
		},
		{
			name:       "rule9c_duplicate_session_meta_direct",
			wantSubstr: "duplicate session_meta",
			conv: &fnConverter{fn: func(_ context.Context, _ convert.Input, emit func(convert.Record) error) error {
				if err := emit(validMeta("s1", nil)); err != nil {
					return err
				}
				return emit(validMeta("s1", nil))
			}},
		},
		{
			name:       "rule9d_per_file_session_meta_through_kit",
			wantSubstr: "duplicate session_meta",
			conv: &fnConverter{fn: func(_ context.Context, in convert.Input, emit func(convert.Record) error) error {
				em, err := kit.NewEmitter(kit.Config{Harness: "claude", ParserVersion: "claude-1", AgentName: "claude-code"}, emit)
				if err != nil {
					return err
				}
				for _, f := range kit.SortFiles(in.Files) {
					sess := em.Sessions().Ensure("shared-sess", f.NativeRelativePath, false, "", "")
					meta := kit.BuildSessionMeta(sess, "claude-code", "claude-1", "1.0.0", nil)
					if err := em.EmitSessionMeta(meta); err != nil {
						return err
					}
				}
				return nil
			}},
		},
		{
			name:       "rule10a_sessions_exceed_cap_with_full_steps",
			opts:       &kittest.ConformanceOptions{MaxSessionsPerRun: 2},
			wantSubstr: "MaxSessionsPerRun",
			conv: &fnConverter{fn: func(_ context.Context, _ convert.Input, emit func(convert.Record) error) error {
				for i := 1; i <= 3; i++ {
					sid := fmt.Sprintf("s%d", i)
					if err := emit(validStep(sid, 1, "hi")); err != nil {
						return err
					}
					if err := emit(validMeta(sid, nil)); err != nil {
						return err
					}
				}
				return nil
			}},
		},
		{
			name:       "rule10b_session_meta_beyond_cap_missing_index_only",
			opts:       &kittest.ConformanceOptions{MaxSessionsPerRun: 2},
			wantSubstr: "stats.index_only=true",
			conv: &fnConverter{fn: func(_ context.Context, _ convert.Input, emit func(convert.Record) error) error {
				for i := 1; i <= 3; i++ {
					sid := fmt.Sprintf("s%d", i)
					if err := emit(validMeta(sid, nil)); err != nil {
						return err
					}
				}
				return nil
			}},
		},
		{
			name:       "rule11_nondeterministic_output_across_runs",
			wantSubstr: "non-deterministic",
			conv: &fnConverter{fn: func(_ context.Context, _ convert.Input, emit func(convert.Record) error) error {
				n := nondetCounter.Add(1)
				if err := emit(validStep("s1", 1, fmt.Sprintf("run-%d", n))); err != nil {
					return err
				}
				return emit(validMeta("s1", nil))
			}},
		},
		{
			name:       "rule12_empty_output_rejected_by_default",
			wantSubstr: "emitted 0 records",
			conv: &fnConverter{fn: func(_ context.Context, _ convert.Input, _ func(convert.Record) error) error {
				return nil
			}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expectKitTestFailure(t, tc.wantSubstr, func(tb testing.TB) {
				kittest.CheckConformance(tb, tc.conv, makeTwoFiles, tc.opts)
			})
		})
	}

	// Positive opt-in for AllowEmpty.
	t.Run("rule12_empty_output_allowed_when_opted_in", func(t *testing.T) {
		kittest.CheckConformance(t, &fnConverter{fn: func(_ context.Context, _ convert.Input, _ func(convert.Record) error) error {
			return nil
		}}, makeTwoFiles, &kittest.ConformanceOptions{AllowEmpty: true})
	})

	// Rule 3b: stripped Hub-owned dimension fields rejected directly via ValidateOutputLines.
	t.Run("rule3b_usage_with_hub_dimension_field_rejected", func(t *testing.T) {
		lineWithDim := []byte(`{"type":"usage_record","session_id":"s1","dedupe_key":"claude:k:1","event_ts":"2026-11-28T10:00:00Z","model":"m","status":"ok","calls":1,"token_status":"reported","project_id":"spoofed"}`)
		metaLine, _ := convert.MarshalRecord(validMeta("s1", nil))
		expectKitTestFailure(t, "Hub-owned dimension fields", func(tb testing.TB) {
			kittest.ValidateOutputLines(tb, "claude", [][]byte{lineWithDim, metaLine}, nil)
		})
	})
}

type leakyUsageOnlyConverter struct{}

func (*leakyUsageOnlyConverter) Harness() string       { return "claude" }
func (*leakyUsageOnlyConverter) ParserVersion() string { return "claude-1" }
func (*leakyUsageOnlyConverter) ATIFSchemaVersion() string {
	return telemetrycontract.ATIFSchemaVersionV18
}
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

func TestValidateOutputLines_Rejects10001FullSessionsEvenWhenConverterUnlimited(t *testing.T) {
	// A converter configured UnlimitedSessions emitting atif_step for 10,001
	// sessions must FAIL ValidateOutputLines because the production convert
	// job's stream parser enforces DefaultMaxSessionsPerRun (10,000) and drops
	// the 10,001st session's step.
	const totalSessions = 10_001
	lines := make([][]byte, 0, totalSessions*2)
	for i := 0; i < totalSessions; i++ {
		sid := fmt.Sprintf("s-%05d", i)
		lines = append(lines, []byte(fmt.Sprintf(
			`{"type":"atif_step","session_id":%q,"step":{"step_id":1,"source":"user","message":"hi","extra":{"scion":{"scion_input_channel":"unknown"}}}}`,
			sid,
		)))
	}
	for i := 0; i < totalSessions; i++ {
		sid := fmt.Sprintf("s-%05d", i)
		lines = append(lines, []byte(fmt.Sprintf(
			`{"type":"session_meta","session_id":%q,"native_relative_path":".claude/projects/-w/%s.jsonl","agent":{"name":"claude-code","version":"2.1.0"},"is_subagent":false,"parent_session_id":null}`,
			sid, sid,
		)))
	}

	expectKitTestFailure(t, "dropped 1 atif_step", func(tb testing.TB) {
		kittest.ValidateOutputLines(tb, "claude", lines, &kittest.ConformanceOptions{
			MaxSessionsPerRun: kit.UnlimitedSessions,
		})
	})
}

func TestVerifyConverterStream_RejectsATIFByteCapDegradation(t *testing.T) {
	// Feed one session with 67 steps of ~990 KiB each so only the 67th step
	// crosses MaxATIFAccumulationBytes (64 MiB). Even though
	// closeAndRemoveStepWriter clears the session's step spool handles,
	// VerifyConverterStream must still distinguish ATIF-byte-cap degradation
	// from OverSessionCap and report DroppedSteps == 1, DegradedSessions == 1,
	// causing ValidateOutputLines to reject.
	const numSteps = 67
	bigMsg := strings.Repeat("a", 990*1024)
	lines := make([][]byte, 0, numSteps+1)
	for i := 1; i <= numSteps; i++ {
		lines = append(lines, []byte(fmt.Sprintf(
			`{"type":"atif_step","session_id":"big-sess","step":{"step_id":%d,"source":"user","message":%q,"extra":{"scion":{"scion_input_channel":"unknown"}}}}`,
			i, bigMsg,
		)))
	}
	lines = append(lines, []byte(`{"type":"session_meta","session_id":"big-sess","native_relative_path":".claude/projects/-w/big-sess.jsonl","agent":{"name":"claude-code","version":"2.1.0"},"is_subagent":false,"parent_session_id":null}`))

	res, err := stream.VerifyConverterStream(lines, stream.VerifyOptions{Harness: "claude"})
	if err != nil {
		t.Fatalf("VerifyConverterStream unexpected error: %v", err)
	}
	if res.DroppedSteps != 1 || res.DegradedSessions != 1 || res.ATIFTrajectories != 0 {
		t.Fatalf("VerifyConverterStream = {DroppedSteps:%d DegradedSessions:%d ATIFTrajectories:%d}, want {1, 1, 0}",
			res.DroppedSteps, res.DegradedSessions, res.ATIFTrajectories)
	}

	expectKitTestFailure(t, "ATIF exceeds 67108864 byte cap", func(tb testing.TB) {
		kittest.ValidateOutputLines(tb, "claude", lines, nil)
	})
}

func TestCheckConformance_VariesWorkDir(t *testing.T) {
	// A converter that embeds in.WorkDir into output must fail CheckConformance
	// both when makeInput supplies WorkDir and when makeInput leaves it empty.
	leakingConv := &fnConverter{
		fn: func(_ context.Context, in convert.Input, emit func(convert.Record) error) error {
			return emit(convert.Record{
				Type: convert.RecordTypeSessionMeta,
				SessionMeta: &convert.SessionMeta{
					SessionID:          "s-wd",
					NativeRelativePath: ".claude/projects/-w/s-wd.jsonl",
					Agent:              atifv18.Agent{Name: "claude-code", Version: "2.1.0"},
					Stats: map[string]any{
						"parse_error": map[string]any{
							"count":       1,
							"first_error": "leaked " + in.WorkDir,
						},
					},
				},
			})
		},
	}

	expectKitTestFailure(t, "non-deterministic", func(tb testing.TB) {
		kittest.CheckConformance(tb, leakingConv, func() convert.Input {
			return convert.Input{
				WorkDir: t.TempDir(),
				Files: []convert.File{{
					NativeRelativePath: ".claude/projects/-w/s-wd.jsonl",
					Reader:             strings.NewReader("ok\n"),
				}},
			}
		}, nil)
	})

	expectKitTestFailure(t, "non-deterministic", func(tb testing.TB) {
		kittest.CheckConformance(tb, leakingConv, func() convert.Input {
			return convert.Input{
				Files: []convert.File{{
					NativeRelativePath: ".claude/projects/-w/s-wd.jsonl",
					Reader:             strings.NewReader("ok\n"),
				}},
			}
		}, nil)
	})

	// A kit.Emitter-backed converter with WorkDir set passes CheckConformance
	// even when RecordParseError includes in.WorkDir and >256 runes of detail.
	sanitizedConv := &fnConverter{
		fn: func(_ context.Context, in convert.Input, emit func(convert.Record) error) error {
			em, err := kit.NewEmitter(kit.Config{
				Harness:       "claude",
				ParserVersion: "claude-1",
				AgentName:     "claude-code",
				WorkDir:       in.WorkDir,
			}, emit)
			if err != nil {
				return err
			}
			sess := em.Sessions().Ensure("s-wd-ok", ".claude/projects/-w/s-wd-ok.jsonl", false, "", "")
			sess.RecordParseError("open " + in.WorkDir + "/tmp/file.db: " + strings.Repeat("x", 300))
			return em.EmitAllSessionMeta("2.1.0", nil)
		},
	}
	res := kittest.CheckConformance(t, sanitizedConv, func() convert.Input {
		return convert.Input{
			WorkDir: t.TempDir(),
			Files: []convert.File{{
				NativeRelativePath: ".claude/projects/-w/s-wd-ok.jsonl",
				Reader:             strings.NewReader("ok\n"),
			}},
		}
	}, nil)
	if len(res.Metas) != 1 {
		t.Fatalf("got %d metas, want 1", len(res.Metas))
	}
}

func TestCheckConformance_NonSeekableAndProductionWrapping(t *testing.T) {
	// A converter that fails when given a non-seekable reader must be rejected.
	seekOnlyConv := &fnConverter{
		fn: func(_ context.Context, in convert.Input, emit func(convert.Record) error) error {
			for _, f := range in.Files {
				if _, ok := f.Reader.(io.ReadSeeker); !ok {
					return fmt.Errorf("expected io.ReadSeeker")
				}
			}
			return emit(convert.Record{
				Type: convert.RecordTypeSessionMeta,
				SessionMeta: &convert.SessionMeta{
					SessionID:          "s-seek",
					NativeRelativePath: ".claude/projects/-w/s-seek.jsonl",
					Agent:              atifv18.Agent{Name: "claude-code", Version: "2.1.0"},
				},
			})
		},
	}
	expectKitTestFailure(t, "expected io.ReadSeeker", func(tb testing.TB) {
		kittest.CheckConformance(tb, seekOnlyConv, func() convert.Input {
			return convert.Input{
				Files: []convert.File{{
					NativeRelativePath: ".claude/projects/-w/s-seek.jsonl",
					Reader:             strings.NewReader("ok\n"),
				}},
			}
		}, nil)
	})

	// A converter that rejects production SeekableLineTracker wrapping must fail.
	noTrackerConv := &fnConverter{
		fn: func(_ context.Context, in convert.Input, emit func(convert.Record) error) error {
			for _, f := range in.Files {
				if _, isTracker := f.Reader.(*convert.SeekableLineTracker); isTracker {
					return fmt.Errorf("unexpected SeekableLineTracker")
				}
			}
			return emit(convert.Record{
				Type: convert.RecordTypeSessionMeta,
				SessionMeta: &convert.SessionMeta{
					SessionID:          "s-trk",
					NativeRelativePath: ".claude/projects/-w/s-trk.jsonl",
					Agent:              atifv18.Agent{Name: "claude-code", Version: "2.1.0"},
				},
			})
		},
	}
	expectKitTestFailure(t, "unexpected SeekableLineTracker", func(tb testing.TB) {
		kittest.CheckConformance(tb, noTrackerConv, func() convert.Input {
			return convert.Input{
				Files: []convert.File{{
					NativeRelativePath: ".claude/projects/-w/s-trk.jsonl",
					Reader:             strings.NewReader("ok\n"),
				}},
			}
		}, nil)
	})

	// MakeLargeInput exercises a non-seekable reader larger than in-memory
	// buffers (here tested with a 256 KiB threshold for fast unit execution
	// while confirming the reader is non-seekable and reads >= minBytes).
	var sawNonSeekableLarge bool
	largeConv := &fnConverter{
		fn: func(_ context.Context, in convert.Input, emit func(convert.Record) error) error {
			var total int64
			for _, f := range in.Files {
				if f.Reader == nil {
					continue
				}
				n, err := io.Copy(io.Discard, f.Reader)
				if err != nil {
					return err
				}
				total += n
				if _, ok := f.Reader.(io.Seeker); !ok && total >= 256<<10 {
					sawNonSeekableLarge = true
				}
			}
			return emit(convert.Record{
				Type: convert.RecordTypeSessionMeta,
				SessionMeta: &convert.SessionMeta{
					SessionID:          "s-large",
					NativeRelativePath: ".claude/projects/-w/s-large.jsonl",
					Agent:              atifv18.Agent{Name: "claude-code", Version: "2.1.0"},
				},
			})
		},
	}
	kittest.CheckConformance(t, largeConv, func() convert.Input {
		return convert.Input{
			Files: []convert.File{{
				NativeRelativePath: ".claude/projects/-w/s-large.jsonl",
				Reader:             strings.NewReader("small\n"),
			}},
		}
	}, &kittest.ConformanceOptions{
		LargeNonSeekableMinBytes: 256 << 10,
		MakeLargeInput: func(minBytes int64) convert.Input {
			return convert.Input{
				Files: []convert.File{{
					NativeRelativePath: ".claude/projects/-w/s-large.jsonl",
					Reader:             &repeatingLineReader{target: minBytes},
				}},
			}
		},
	})
	if !sawNonSeekableLarge {
		t.Fatal("expected MakeLargeInput to exercise a non-seekable reader >= LargeNonSeekableMinBytes")
	}
}
