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

// Package kittest provides reusable conformance, fuzz-invariant, and
// memory-slope test helpers for Track 2 L1 harness converters under
// pkg/trajectory/convert/.
package kittest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convjob/stream"
)

// MinDeterminismRuns is the minimum number of repeated in-process conversions
// required to catch map-iteration-order non-determinism (contract-v3 §F).
const MinDeterminismRuns = 20

// DefaultLargeNonSeekableMinBytes is the default minimum byte size (5 MiB) for
// ConformanceOptions.MakeLargeInput, exceeding in-memory non-seekable buffers
// such as pi's 4 MiB cap.
const DefaultLargeNonSeekableMinBytes int64 = 5 << 20

// ConformanceOptions configures CheckConformance,
// CheckFuzzInvariantsWithOptions, and ValidateOutputLines.
type ConformanceOptions struct {
	// DeterminismRuns is the number of repeated in-process conversions to
	// compare for byte-identical output. Values < MinDeterminismRuns (20) are
	// raised to MinDeterminismRuns.
	DeterminismRuns int
	// MaxSessionIDBytes caps allowed emitted session_id byte length (defaults
	// to kit.MaxSessionIDBytes = 256).
	MaxSessionIDBytes int
	// MaxSessionsPerRun caps full ATIF-emitting sessions per run (defaults to
	// kit.DefaultMaxSessionsPerRun = 10,000; pass kit.UnlimitedSessions for
	// legacy converters such as claude-1).
	MaxSessionsPerRun int
	// SkipReverseFileOrder disables reversing in.Files on odd runs (default
	// false: odd runs reverse in.Files to prove file-order independence).
	SkipReverseFileOrder bool
	// SkipVaryWorkDir disables varying Input.WorkDir across runs to verify
	// that WorkDir paths never leak into output (default false).
	SkipVaryWorkDir bool
	// SkipNonSeekable disables the non-seekable io.Reader conformance pass
	// (default false).
	SkipNonSeekable bool
	// MakeLargeInput optionally supplies a generator for an input stream
	// larger than LargeNonSeekableMinBytes (default 5 MiB) so CheckConformance
	// exercises non-seekable readers larger than in-memory buffers.
	MakeLargeInput func(minBytes int64) convert.Input
	// LargeNonSeekableMinBytes overrides the minimum byte count required from
	// MakeLargeInput (defaults to DefaultLargeNonSeekableMinBytes = 5 MiB).
	LargeNonSeekableMinBytes int64
	// AllowEmpty permits a converter to emit 0 records in CheckConformance.
	// By default (false), empty output fails CheckConformance so a no-op
	// converter cannot pass vacuously.
	AllowEmpty bool
	// ParserVersion overrides the parser_version passed to the convjob/stream
	// acceptance oracle. CheckConformance and CheckFuzzInvariantsWithOptions
	// default this to conv.ParserVersion(); direct ValidateOutputLines callers
	// fall back to harness + "-1" when empty.
	ParserVersion string
}

func resolveConformanceOptions(opts *ConformanceOptions) ConformanceOptions {
	cfg := ConformanceOptions{
		DeterminismRuns:          MinDeterminismRuns,
		MaxSessionIDBytes:        kit.MaxSessionIDBytes,
		MaxSessionsPerRun:        kit.DefaultMaxSessionsPerRun,
		LargeNonSeekableMinBytes: DefaultLargeNonSeekableMinBytes,
	}
	if opts != nil {
		if opts.DeterminismRuns > cfg.DeterminismRuns {
			cfg.DeterminismRuns = opts.DeterminismRuns
		}
		if opts.MaxSessionIDBytes > 0 {
			cfg.MaxSessionIDBytes = opts.MaxSessionIDBytes
		}
		if opts.MaxSessionsPerRun != 0 {
			cfg.MaxSessionsPerRun = opts.MaxSessionsPerRun
		}
		if opts.LargeNonSeekableMinBytes > 0 {
			cfg.LargeNonSeekableMinBytes = opts.LargeNonSeekableMinBytes
		}
		cfg.SkipReverseFileOrder = opts.SkipReverseFileOrder
		cfg.SkipVaryWorkDir = opts.SkipVaryWorkDir
		cfg.SkipNonSeekable = opts.SkipNonSeekable
		cfg.MakeLargeInput = opts.MakeLargeInput
		cfg.AllowEmpty = opts.AllowEmpty
		cfg.ParserVersion = opts.ParserVersion
	}
	return cfg
}

// Result holds the validated output records from run 0 of CheckConformance.
type Result struct {
	Lines [][]byte
	Usage []telemetrycontract.UsageRecordInput
	Steps []atifv18.Step
	Metas []convert.SessionMeta
}

// CheckConformance runs conv on makeInput() at least 20 times in one process
// and asserts all Track 2 L1 output invariants (contract v1 §2/§3 and
// contract-v3 §E/§F):
//   - no error and no panic;
//   - non-empty output (unless opts.AllowEmpty is true);
//   - every encoded JSONL line <= telemetrycontract.MaxNormalizerLineBytes (1 MiB);
//   - every line passes its matching L1 validator (ValidateUsageRecordLine with
//     0 stripped dimension fields, ValidateSessionMetaLine, ValidateATIFStepLine)
//     and ATIF-v1.8 JSON Schema;
//   - strictly monotonic ATIF step_id per session;
//   - run-wide unique dedupe_key on usage_records;
//   - non-empty session_id <= MaxSessionIDBytes (default 256 bytes) on every
//     record type;
//   - exactly one session_meta per session_id covering every session that
//     emitted atif_step or usage_record lines;
//   - valid stats.parse_error shape ({count >= 1, first_error <= 256 runes});
//   - sessions-per-run cap (<= MaxSessionsPerRun full ATIF sessions; extra
//     sessions marked index_only with index_only_reason);
//   - byte-identical output across all >= 20 repeated conversions (including
//     with reversed input file order on odd runs).
func CheckConformance(t testing.TB, conv convert.Converter, makeInput func() convert.Input, opts *ConformanceOptions) Result {
	t.Helper()
	if conv == nil {
		t.Fatal("kittest.CheckConformance: nil converter")
	}
	if makeInput == nil {
		t.Fatal("kittest.CheckConformance: nil makeInput")
	}
	cfg := resolveConformanceOptions(opts)
	if cfg.ParserVersion == "" {
		cfg.ParserVersion = conv.ParserVersion()
	}

	firstIn := makeInput()
	hasExplicitWorkDir := firstIn.WorkDir != ""
	first := runOnceNoPanic(t, conv, firstIn, false)
	if len(first.Lines) == 0 && !cfg.AllowEmpty {
		t.Fatal("kittest.CheckConformance: converter emitted 0 records (set ConformanceOptions.AllowEmpty=true if empty output is expected)")
	}
	ValidateOutputLines(t, conv.Harness(), first.Lines, &cfg)

	var shortWorkDir, longWorkDir string
	if !cfg.SkipVaryWorkDir {
		base := t.TempDir()
		shortWorkDir = filepath.Join(base, "w")
		longWorkDir = filepath.Join(base, "workdir-determinism-check-long-prefix-0123456789abcdef")
		if err := os.MkdirAll(shortWorkDir, 0o755); err != nil {
			t.Fatalf("kittest: mkdir shortWorkDir: %v", err)
		}
		if err := os.MkdirAll(longWorkDir, 0o755); err != nil {
			t.Fatalf("kittest: mkdir longWorkDir: %v", err)
		}
	}

	for run := 1; run < cfg.DeterminismRuns; run++ {
		reverse := !cfg.SkipReverseFileOrder && run%2 == 1
		in := makeInput()
		if !cfg.SkipVaryWorkDir && hasExplicitWorkDir {
			if run%2 == 1 {
				in.WorkDir = longWorkDir
			} else {
				in.WorkDir = shortWorkDir
			}
		}
		// Exercise production SeekableLineTracker stream wrapping (matching
		// sciontool internal trajectory-convert via convert.OpenSpooledFile)
		// on seekable readers.
		if run == 1 {
			in = wrapProductionSeekable(in)
		}
		next := runOnceNoPanic(t, conv, in, reverse)
		assertLinesEqual(t, first.Lines, next.Lines, fmt.Sprintf("run %d (reverse=%v)", run, reverse))
	}

	// When makeInput leaves WorkDir empty, still verify that varying WorkDir
	// across two distinct non-empty directories produces byte-identical output
	// (without breaking tests that specifically exercise WorkDir=="").
	if !cfg.SkipVaryWorkDir && !hasExplicitWorkDir {
		inShort := makeInput()
		inShort.WorkDir = shortWorkDir
		resShort := runOnceNoPanic(t, conv, inShort, false)
		ValidateOutputLines(t, conv.Harness(), resShort.Lines, &cfg)

		inLong := makeInput()
		inLong.WorkDir = longWorkDir
		resLong := runOnceNoPanic(t, conv, inLong, false)
		assertLinesEqual(t, resShort.Lines, resLong.Lines, "varied WorkDir (short vs long)")
	}

	// Exercise non-seekable io.Reader wrapping (stripping io.Seeker,
	// io.ReaderAt, etc.) and verify valid, deterministic output.
	if !cfg.SkipNonSeekable {
		ns1In, _ := wrapNonSeekable(makeInput())
		ns1 := runOnceNoPanic(t, conv, ns1In, false)
		if len(ns1.Lines) == 0 && !cfg.AllowEmpty {
			t.Fatal("kittest.CheckConformance: converter emitted 0 records on non-seekable reader")
		}
		ValidateOutputLines(t, conv.Harness(), ns1.Lines, &cfg)

		ns2In, _ := wrapNonSeekable(makeInput())
		ns2 := runOnceNoPanic(t, conv, ns2In, !cfg.SkipReverseFileOrder)
		assertLinesEqual(t, ns1.Lines, ns2.Lines, "non-seekable reader determinism")

		if cfg.MakeLargeInput != nil {
			minBytes := cfg.LargeNonSeekableMinBytes
			large1In, read1 := wrapNonSeekable(cfg.MakeLargeInput(minBytes))
			large1 := runOnceNoPanic(t, conv, large1In, false)
			if *read1 < minBytes {
				t.Fatalf("kittest.CheckConformance: MakeLargeInput read %d bytes, want >= %d", *read1, minBytes)
			}
			if len(large1.Lines) == 0 && !cfg.AllowEmpty {
				t.Fatal("kittest.CheckConformance: converter emitted 0 records on large non-seekable reader")
			}
			ValidateOutputLines(t, conv.Harness(), large1.Lines, &cfg)

			large2In, _ := wrapNonSeekable(cfg.MakeLargeInput(minBytes))
			large2 := runOnceNoPanic(t, conv, large2In, !cfg.SkipReverseFileOrder)
			assertLinesEqual(t, large1.Lines, large2.Lines, "large non-seekable reader determinism")
		}
	}
	return first
}

// CheckFuzzInvariants is a fast invariant checker designed for direct use
// inside any converter's Fuzz* target using contract-v3 §F defaults
// (MaxSessionIDBytes = 256, MaxSessionsPerRun = 10,000).
func CheckFuzzInvariants(t testing.TB, conv convert.Converter, makeInput func() convert.Input) [][]byte {
	t.Helper()
	return CheckFuzzInvariantsWithOptions(t, conv, makeInput, nil)
}

// CheckFuzzInvariantsWithOptions runs conv twice (the second time with
// reversed in.Files order), asserts no panic/error, byte-identical output,
// and full L1 + ATIF schema + dedupe_key + session_meta + parse_error +
// session-cap invariants.
func CheckFuzzInvariantsWithOptions(t testing.TB, conv convert.Converter, makeInput func() convert.Input, opts *ConformanceOptions) [][]byte {
	t.Helper()
	if conv == nil {
		t.Fatal("kittest.CheckFuzzInvariants: nil converter")
	}
	cfg := resolveConformanceOptions(opts)
	if cfg.ParserVersion == "" {
		cfg.ParserVersion = conv.ParserVersion()
	}
	r1 := runOnceNoPanic(t, conv, makeInput(), false)
	r2 := runOnceNoPanic(t, conv, makeInput(), true)
	if len(r1.Lines) != len(r2.Lines) {
		t.Fatalf("kittest: non-deterministic line count: %d vs %d", len(r1.Lines), len(r2.Lines))
	}
	for i := range r1.Lines {
		if !bytes.Equal(r1.Lines[i], r2.Lines[i]) {
			t.Fatalf("kittest: non-deterministic bytes on line %d", i)
		}
	}
	ValidateOutputLines(t, conv.Harness(), r1.Lines, &cfg)
	return r1.Lines
}

// ValidateOutputLines validates an encoded stream of converter JSONL lines
// using the convert job's REAL acceptance path (convjob.VerifyConverterStream:
// outputStreamParser + ATIF trajectory assembly/schema validation) as the
// primary oracle, asserting zero drops, skips, duplicate merges, degraded
// sessions, or protocol errors, followed by strict converter-contract checks
// (non-empty/capped session_id, zero stripped usage dims, parse_error shape,
// session_meta cardinality, and index_only cap metadata).
func ValidateOutputLines(t testing.TB, harness string, lines [][]byte, opts *ConformanceOptions) {
	t.Helper()
	cfg := resolveConformanceOptions(opts)

	// 1. Primary oracle: run the convert job's REAL per-line ingestion and
	// ATIF trajectory assembly path (pkg/trajectory/convjob/stream), asserting
	// zero drops/merges/degradations. The oracle always models the production
	// convert job's DefaultMaxSessionsPerRun (10,000) cap, even when a legacy
	// converter (such as claude-1) disables its own kit-side cap.
	if len(lines) > 0 {
		pv := cfg.ParserVersion
		if pv == "" {
			pv = harness + "-1"
		}
		verifyRes, err := stream.VerifyConverterStream(lines, stream.VerifyOptions{
			Harness:           harness,
			ParserVersion:     pv,
			MaxSessionsPerRun: stream.DefaultMaxSessionsPerRun,
		})
		if err != nil {
			t.Fatalf("convjob acceptance oracle rejected stream: %v", err)
		}
		if verifyRes.DroppedLines > 0 {
			t.Fatalf("convjob acceptance oracle dropped %d line(s) (first_error=%q)",
				verifyRes.DroppedLines, verifyRes.FirstDropError)
		}
		if verifyRes.DuplicateUsageMerged > 0 {
			t.Fatalf("convjob acceptance oracle merged %d duplicate dedupe_key usage record(s)",
				verifyRes.DuplicateUsageMerged)
		}
		if verifyRes.DroppedSteps > 0 {
			t.Fatalf("convjob acceptance oracle dropped %d atif_step record(s)", verifyRes.DroppedSteps)
		}
		if verifyRes.DegradedSessions > 0 {
			t.Fatalf("convjob acceptance oracle degraded %d session(s)", verifyRes.DegradedSessions)
		}
		if len(verifyRes.MissingMetaSessions) > 0 {
			t.Fatalf("convjob acceptance oracle found %d session(s) without a session_meta: %v",
				len(verifyRes.MissingMetaSessions), verifyRes.MissingMetaSessions)
		}
		if len(verifyRes.ATIFErrors) > 0 {
			t.Fatalf("convjob acceptance oracle ATIF assembly/schema failed: %v", verifyRes.ATIFErrors)
		}
	}

	// 2. Strict converter-level checks covering invariants that the convert
	// job normalizes or strips silently (session_id cap, stripped usage dims,
	// stats.parse_error shape, duplicate session_meta, index_only metadata).
	seenDedupe := make(map[string]struct{})
	prevStepBySession := make(map[string]int)
	stepSessions := make(map[string]bool)
	usageSessions := make(map[string]bool)
	metaSessions := make(map[string]bool)
	metaCount := 0

	for i, line := range lines {
		if len(line) > telemetrycontract.MaxNormalizerLineBytes {
			t.Fatalf("line %d exceeded MaxNormalizerLineBytes: %d > %d", i, len(line), telemetrycontract.MaxNormalizerLineBytes)
		}
		var env struct {
			Type      string          `json:"type"`
			SessionID string          `json:"session_id"`
			Step      json.RawMessage `json:"step"`
		}
		if err := json.Unmarshal(line, &env); err != nil {
			t.Fatalf("line %d invalid JSON: %v", i, err)
		}
		switch env.Type {
		case convert.RecordTypeUsage:
			u, strippedDims, err := telemetrycontract.ValidateUsageRecordLine(line, harness)
			if err != nil {
				t.Fatalf("line %d ValidateUsageRecordLine failed: %v", i, err)
			}
			if strippedDims > 0 {
				t.Fatalf("line %d usage_record emitted %d Hub-owned dimension fields", i, strippedDims)
			}
			if u.SessionID == "" {
				t.Fatalf("line %d usage_record has empty session_id", i)
			}
			if len(u.SessionID) > cfg.MaxSessionIDBytes {
				t.Fatalf("line %d usage session_id exceeds %d bytes: len=%d", i, cfg.MaxSessionIDBytes, len(u.SessionID))
			}
			if _, dup := seenDedupe[u.DedupeKey]; dup {
				t.Fatalf("line %d duplicate dedupe_key %q", i, u.DedupeKey)
			}
			seenDedupe[u.DedupeKey] = struct{}{}
			usageSessions[u.SessionID] = true

		case convert.RecordTypeATIFStep:
			sid, st, err := telemetrycontract.ValidateATIFStepLine(line, prevStepBySession[env.SessionID])
			if err != nil {
				t.Fatalf("line %d ValidateATIFStepLine failed: %v", i, err)
			}
			if sid == "" {
				t.Fatalf("line %d atif_step has empty session_id", i)
			}
			if len(sid) > cfg.MaxSessionIDBytes {
				t.Fatalf("line %d step session_id exceeds %d bytes: len=%d", i, cfg.MaxSessionIDBytes, len(sid))
			}
			if st.StepID != prevStepBySession[sid]+1 {
				t.Fatalf("line %d atif_step for session %q has non-sequential step_id %d (want %d)",
					i, sid, st.StepID, prevStepBySession[sid]+1)
			}
			if err := atifv18.ValidateStepJSON(env.Step); err != nil {
				t.Fatalf("line %d ValidateStepJSON failed: %v", i, err)
			}
			prevStepBySession[sid] = st.StepID
			stepSessions[sid] = true

		case convert.RecordTypeSessionMeta:
			meta, _, err := telemetrycontract.ValidateSessionMetaLine(line, harness)
			if err != nil {
				t.Fatalf("line %d ValidateSessionMetaLine failed: %v", i, err)
			}
			if meta.SessionID == "" {
				t.Fatalf("line %d session_meta has empty session_id", i)
			}
			if len(meta.SessionID) > cfg.MaxSessionIDBytes {
				t.Fatalf("line %d session_meta session_id exceeds %d bytes: len=%d", i, cfg.MaxSessionIDBytes, len(meta.SessionID))
			}
			if metaSessions[meta.SessionID] {
				t.Fatalf("line %d duplicate session_meta for session %q", i, meta.SessionID)
			}
			metaSessions[meta.SessionID] = true
			metaCount++

			if err := validateSessionMetaStatsParseError(meta.Stats); err != nil {
				t.Fatalf("line %d session_meta %q invalid stats.parse_error: %v", i, meta.SessionID, err)
			}
			if cfg.MaxSessionsPerRun > 0 && metaCount > cfg.MaxSessionsPerRun {
				idxOnly, _ := meta.Stats["index_only"].(bool)
				reason, _ := meta.Stats["index_only_reason"].(string)
				if !idxOnly || reason == "" {
					t.Fatalf("line %d session_meta %q (#%d) exceeded MaxSessionsPerRun (%d) without stats.index_only=true and non-empty index_only_reason",
						i, meta.SessionID, metaCount, cfg.MaxSessionsPerRun)
				}
				if stepSessions[meta.SessionID] {
					t.Fatalf("line %d index_only session %q emitted atif_step records beyond MaxSessionsPerRun (%d)",
						i, meta.SessionID, cfg.MaxSessionsPerRun)
				}
			}

		default:
			t.Fatalf("line %d unexpected record type %q", i, env.Type)
		}
	}

	if cfg.MaxSessionsPerRun > 0 && len(stepSessions) > cfg.MaxSessionsPerRun {
		t.Fatalf("%d distinct sessions emitted atif_step records, exceeding MaxSessionsPerRun (%d)",
			len(stepSessions), cfg.MaxSessionsPerRun)
	}
	for sid := range stepSessions {
		if !metaSessions[sid] {
			t.Fatalf("session %q emitted atif_step records without a session_meta", sid)
		}
	}
	for sid := range usageSessions {
		if !metaSessions[sid] {
			t.Fatalf("session %q emitted usage_record records without a session_meta", sid)
		}
	}
}

// validateSessionMetaStatsParseError enforces contract-v3 §E:
// when stats.parse_error is present, it must be an object containing only
// count (integer >= 1) and optional first_error (string <= 256 runes).
func validateSessionMetaStatsParseError(stats map[string]any) error {
	if stats == nil {
		return nil
	}
	raw, exists := stats["parse_error"]
	if !exists {
		return nil
	}
	obj, ok := raw.(map[string]any)
	if !ok || obj == nil {
		return fmt.Errorf("must be a JSON object, got %T", raw)
	}
	for k := range obj {
		if k != "count" && k != "first_error" {
			return fmt.Errorf("disallowed key %q inside stats.parse_error", k)
		}
	}
	rawCnt, hasCnt := obj["count"]
	if !hasCnt {
		return fmt.Errorf("missing required count field")
	}
	cnt, ok := rawCnt.(float64)
	if !ok || math.IsNaN(cnt) || math.IsInf(cnt, 0) || cnt < 1 || cnt != math.Trunc(cnt) {
		return fmt.Errorf("count must be an integer >= 1, got %v (%T)", rawCnt, rawCnt)
	}
	if rawFE, hasFE := obj["first_error"]; hasFE && rawFE != nil {
		fe, ok := rawFE.(string)
		if !ok {
			return fmt.Errorf("first_error must be a string, got %T", rawFE)
		}
		if utf8.RuneCountInString(fe) > kit.MaxParseErrorFirstErrorRunes {
			return fmt.Errorf("first_error exceeds %d runes (got %d)", kit.MaxParseErrorFirstErrorRunes, utf8.RuneCountInString(fe))
		}
	}
	return nil
}

// countingNonSeekableReader implements ONLY io.Reader (stripping io.Seeker,
// io.ReaderAt, io.WriterTo, etc.) while counting total bytes read.
type countingNonSeekableReader struct {
	r     io.Reader
	total *int64
}

func (c *countingNonSeekableReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if c.total != nil {
		*c.total += int64(n)
	}
	return n, err
}

func wrapProductionSeekable(in convert.Input) convert.Input {
	if len(in.Files) == 0 {
		return in
	}
	files := make([]convert.File, len(in.Files))
	copy(files, in.Files)
	for i := range files {
		if files[i].Reader == nil {
			continue
		}
		if _, already := files[i].Reader.(*convert.SeekableLineTracker); already {
			continue
		}
		if rs, ok := files[i].Reader.(io.ReadSeeker); ok {
			files[i].Reader = convert.NewSeekableLineTracker(rs, 0)
		}
	}
	in.Files = files
	return in
}

func wrapNonSeekable(in convert.Input) (convert.Input, *int64) {
	var total int64
	if len(in.Files) == 0 {
		return in, &total
	}
	files := make([]convert.File, len(in.Files))
	copy(files, in.Files)
	for i := range files {
		if files[i].Reader == nil {
			continue
		}
		files[i].Reader = &countingNonSeekableReader{r: files[i].Reader, total: &total}
	}
	in.Files = files
	return in, &total
}

func assertLinesEqual(t testing.TB, want, got [][]byte, label string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("kittest: non-deterministic line count on %s: got %d, want %d", label, len(got), len(want))
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Fatalf("kittest: non-deterministic bytes on %s line %d:\nwant: %s\ngot:  %s", label, i, want[i], got[i])
		}
	}
}

func runOnceNoPanic(t testing.TB, conv convert.Converter, in convert.Input, reverseFiles bool) (res Result) {
	t.Helper()
	if reverseFiles && len(in.Files) > 1 {
		files := make([]convert.File, len(in.Files))
		copy(files, in.Files)
		for i, j := 0, len(files)-1; i < j; i, j = i+1, j-1 {
			files[i], files[j] = files[j], files[i]
		}
		in.Files = files
	}
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("kittest: converter panicked: %v", r)
		}
	}()
	err := conv.Convert(context.Background(), in, func(rec convert.Record) error {
		b, err := convert.MarshalRecord(rec)
		if err != nil {
			return fmt.Errorf("marshal %s: %w", rec.Type, err)
		}
		if len(b) == 0 {
			return nil
		}
		res.Lines = append(res.Lines, b)
		switch rec.Type {
		case convert.RecordTypeUsage:
			if rec.Usage != nil {
				res.Usage = append(res.Usage, *rec.Usage)
			}
		case convert.RecordTypeATIFStep:
			if rec.ATIFStep != nil {
				res.Steps = append(res.Steps, *rec.ATIFStep)
			}
		case convert.RecordTypeSessionMeta:
			if rec.SessionMeta != nil {
				res.Metas = append(res.Metas, *rec.SessionMeta)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("kittest: Convert returned error: %v", err)
	}
	return res
}

// MemorySlopeConfig configures CheckMemorySlope.
type MemorySlopeConfig struct {
	// SmallBytes is the smaller input size (default 25 MiB).
	SmallBytes int64
	// LargeBytes is the larger input size (default 100 MiB).
	LargeBytes int64
	// SampleEveryRecords triggers runtime.GC + HeapAlloc sampling every N
	// emitted records of ANY type (usage, step, or session_meta) during
	// Convert so retained per-request heap is measured while live even for
	// converters that emit usage without steps (default 20,000).
	SampleEveryRecords int
	// SampleEverySteps is a legacy alias for SampleEveryRecords when
	// SampleEveryRecords <= 0.
	SampleEverySteps int
	// MaxBytesPerRequest is the upper bound on live-heap growth per additional
	// usage record (default 96.0 B/request).
	MaxBytesPerRequest float64
	// MaxProjected2GiBMiB is the upper bound on projected live heap at the
	// 2 GiB raw transcript cap (default 256.0 MiB).
	MaxProjected2GiBMiB float64
	// Projected2GiBRequests is the assumed request count at 2 GiB raw input
	// (default 1,600,000).
	Projected2GiBRequests float64
}

// MemorySlopeResult reports measured heap growth and 2 GiB projection.
type MemorySlopeResult struct {
	SmallHeapBytes   uint64
	LargeHeapBytes   uint64
	SmallSteps       int
	LargeSteps       int
	SmallUsage       int
	LargeUsage       int
	BytesPerRequest  float64
	Projected2GiBMiB float64
}

// CheckMemorySlope runs conv on small-line inputs at two sizes (SmallBytes and
// LargeBytes), measures peak live heap DURING Convert across all emitted
// record types, and asserts that per-request heap growth and the 2 GiB
// projection stay within the configured bounds.
func CheckMemorySlope(
	t testing.TB,
	conv convert.Converter,
	makeInput func(targetBytes int64) convert.Input,
	cfg MemorySlopeConfig,
) MemorySlopeResult {
	t.Helper()
	if cfg.SmallBytes <= 0 {
		cfg.SmallBytes = 25 << 20
	}
	if cfg.LargeBytes <= 0 {
		cfg.LargeBytes = 100 << 20
	}
	sampleEvery := cfg.SampleEveryRecords
	if sampleEvery <= 0 {
		sampleEvery = cfg.SampleEverySteps
	}
	if sampleEvery <= 0 {
		sampleEvery = 20_000
	}
	if cfg.MaxBytesPerRequest <= 0 {
		cfg.MaxBytesPerRequest = 96.0
	}
	if cfg.MaxProjected2GiBMiB <= 0 {
		cfg.MaxProjected2GiBMiB = 256.0
	}
	if cfg.Projected2GiBRequests <= 0 {
		cfg.Projected2GiBRequests = 1_600_000
	}

	measure := func(targetBytes int64) (peakLive uint64, steps, usage int) {
		in := makeInput(targetBytes)
		records := 0
		err := conv.Convert(context.Background(), in, func(rec convert.Record) error {
			records++
			switch rec.Type {
			case convert.RecordTypeATIFStep:
				steps++
			case convert.RecordTypeUsage:
				usage++
			}
			if records%sampleEvery == 0 {
				runtime.GC()
				var ms runtime.MemStats
				runtime.ReadMemStats(&ms)
				if ms.HeapAlloc > peakLive {
					peakLive = ms.HeapAlloc
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("kittest.CheckMemorySlope Convert(%.1f MiB): %v", float64(targetBytes)/(1<<20), err)
		}
		runtime.GC()
		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		if after.HeapAlloc > peakLive {
			peakLive = after.HeapAlloc
		}
		return peakLive, steps, usage
	}

	heapSmall, stepsSmall, usageSmall := measure(cfg.SmallBytes)
	heapLarge, stepsLarge, usageLarge := measure(cfg.LargeBytes)

	deltaUsage := usageLarge - usageSmall
	if deltaUsage <= 0 {
		t.Fatalf("kittest.CheckMemorySlope: expected positive usage growth (%d -> %d)", usageSmall, usageLarge)
	}
	var growth int64
	if heapLarge > heapSmall {
		growth = int64(heapLarge - heapSmall)
	}
	bytesPerReq := float64(growth) / float64(deltaUsage)
	projected2GiBMiB := (float64(heapSmall) + bytesPerReq*cfg.Projected2GiBRequests) / (1 << 20)

	res := MemorySlopeResult{
		SmallHeapBytes:   heapSmall,
		LargeHeapBytes:   heapLarge,
		SmallSteps:       stepsSmall,
		LargeSteps:       stepsLarge,
		SmallUsage:       usageSmall,
		LargeUsage:       usageLarge,
		BytesPerRequest:  bytesPerReq,
		Projected2GiBMiB: projected2GiBMiB,
	}

	t.Logf("kittest memory slope: small=%.1fMiB (usage=%d, heap=%.2fMiB) large=%.1fMiB (usage=%d, heap=%.2fMiB) slope=%.1f B/req projected_2GiB=%.1f MiB",
		float64(cfg.SmallBytes)/(1<<20), usageSmall, float64(heapSmall)/(1<<20),
		float64(cfg.LargeBytes)/(1<<20), usageLarge, float64(heapLarge)/(1<<20),
		bytesPerReq, projected2GiBMiB)

	if bytesPerReq > cfg.MaxBytesPerRequest {
		t.Fatalf("kittest.CheckMemorySlope: per-request heap slope %.1f B/req exceeded bound %.1f B/req",
			bytesPerReq, cfg.MaxBytesPerRequest)
	}
	if projected2GiBMiB > cfg.MaxProjected2GiBMiB {
		t.Fatalf("kittest.CheckMemorySlope: projected 2 GiB live heap %.1f MiB exceeded bound %.1f MiB",
			projected2GiBMiB, cfg.MaxProjected2GiBMiB)
	}
	return res
}
