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

package kit

import (
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
)

const (
	// DegradedStepMarker is the message text written into ATIF steps that
	// degraded due to size or schema-validation limits.
	DegradedStepMarker = "[degraded: record exceeded size or validation limits]"

	// FallbackTruncatedStepMarker is the message text written when Stage 3
	// fallback replaces bulky step content while preserving metrics.
	FallbackTruncatedStepMarker = "[truncated: line exceeded 1 MiB limit]"
)

// Config configures a kit.Emitter for a single converter run.
type Config struct {
	// Harness is the canonical harness name (required, e.g. "claude").
	Harness string
	// ParserVersion is the converter parser_version (required, e.g. "claude-1").
	ParserVersion string
	// AgentName is the ATIF agent.name used for session_meta and degraded
	// fallback records (defaults to Harness).
	AgentName string
	// WorkDir is the optional per-run scratch directory (convert.Input.WorkDir).
	// When set, Emitter strips WorkDir-prefixed paths (along with any other
	// absolute filesystem paths) from session_meta.stats.parse_error.first_error
	// before truncation so per-run temp paths never leak into output or break
	// determinism across reconverts.
	WorkDir string
	// MaxLineBytes caps the full encoded JSONL envelope size (defaults to
	// telemetrycontract.MaxNormalizerLineBytes = 1 MiB).
	MaxLineBytes int
	// MaxIdentifierBytes caps degraded/normalized identifier fields (defaults
	// to DefaultMaxIdentifierBytes = 256).
	MaxIdentifierBytes int
	// MaxSessionIDBytes caps session_id length (defaults to MaxSessionIDBytes = 256).
	MaxSessionIDBytes int
	// MaxSessionsPerRun caps full ATIF-emitting sessions per run (defaults to
	// DefaultMaxSessionsPerRun = 10,000). Ignored when Sessions is supplied.
	MaxSessionsPerRun int
	// AllowLegacySessionIDPrefix preserves literal "h:" session IDs without
	// re-hashing (intended only for legacy claude-1 byte identity; new
	// converters must leave this false).
	AllowLegacySessionIDPrefix bool
	// DefaultDegradedRelPath optionally produces a valid harness-specific
	// native_relative_path when a session_meta's path fails allowlist
	// validation. When nil, derived from telemetrycontract.HarnessTrajectorySpecFor.
	DefaultDegradedRelPath func(origRelPath string) string
	// ShapeGateRequestID optionally filters NativeRequestIDRaw during usage
	// degradation so Track 2 never emits an un-hashable or mismatched ID.
	// When nil, NativeRequestIDRaw is cleared on degraded usage records.
	ShapeGateRequestID func(raw string) string
	// Dedupe is the run-wide dedupe_key uniqueness guard. Created automatically
	// if nil.
	Dedupe *DedupeGuard
	// Sessions is the run-wide session aggregator. Created automatically if nil.
	Sessions *SessionTracker
	// OnUnensuredSession is called when EmitStep or EmitUsage receives a
	// session_id that was never registered via Sessions().Ensure. When nil
	// (default), Emitter returns an error so orphan emissions cannot slip past.
	OnUnensuredSession func(sessionID, recordType string) error
	// OnDegraded optionally overrides where degraded_records increments are
	// recorded (defaults to Sessions.RecordDegraded).
	OnDegraded func(sessionID string)
	// OnParseError optionally overrides where parse errors from dropped
	// records are recorded (defaults to Sessions.RecordParseError).
	OnParseError func(sessionID, msg string)
	// OnDuplicateUsage optionally overrides where duplicate_usage_skipped
	// increments are recorded (defaults to Sessions.RecordDuplicateUsage).
	OnDuplicateUsage func(sessionID string)
	// OnUsageEmitted optionally overrides where usage_records_emitted
	// increments are recorded (defaults to Sessions.RecordUsageEmitted).
	OnUsageEmitted func(sessionID string)
}

// Emitter is the single emit choke point for a converter run. Every
// usage_record, atif_step, and session_meta leaving a converter passes through
// Emitter so that:
//   - every encoded JSONL envelope is <= MaxLineBytes (1 MiB);
//   - every line passes its matching L1 validator (and ATIF-v1.8 JSON Schema
//     for atif_step);
//   - oversized or invalid records degrade to a valid marker form preserving
//     token metrics and are counted in session_meta.stats.degraded_records;
//   - usage_record dedupe_keys are unique run-wide (duplicates skipped and
//     counted in stats.duplicate_usage_skipped);
//   - at most one session_meta is emitted per session_id per run;
//   - sessions beyond MaxSessionsPerRun suppress ATIF steps as index-only.
type Emitter struct {
	cfg                 Config
	emit                func(convert.Record) error
	dedupe              *DedupeGuard
	sessions            *SessionTracker
	lastValidatedStepID map[string]int
	emittedMeta         map[string]bool
}

// NewEmitter validates cfg and returns an Emitter wrapping emit.
func NewEmitter(cfg Config, emit func(convert.Record) error) (*Emitter, error) {
	if emit == nil {
		return nil, fmt.Errorf("kit.NewEmitter: emit callback is nil")
	}
	if cfg.Harness == "" {
		return nil, fmt.Errorf("kit.NewEmitter: Harness is required")
	}
	if cfg.ParserVersion == "" {
		return nil, fmt.Errorf("kit.NewEmitter: ParserVersion is required")
	}
	if cfg.AgentName == "" {
		cfg.AgentName = cfg.Harness
	}
	if cfg.MaxLineBytes <= 0 {
		cfg.MaxLineBytes = telemetrycontract.MaxNormalizerLineBytes
	}
	if cfg.MaxIdentifierBytes <= 0 {
		cfg.MaxIdentifierBytes = DefaultMaxIdentifierBytes
	}
	if cfg.MaxSessionIDBytes <= 0 {
		cfg.MaxSessionIDBytes = MaxSessionIDBytes
	}
	if cfg.MaxSessionsPerRun == 0 {
		cfg.MaxSessionsPerRun = DefaultMaxSessionsPerRun
	}
	dedupe := cfg.Dedupe
	if dedupe == nil {
		dedupe = NewDedupeGuard()
	}
	sessions := cfg.Sessions
	if sessions == nil {
		sessions = NewSessionTrackerWithLimits(cfg.MaxSessionsPerRun, cfg.MaxSessionIDBytes, "")
		sessions.SetAllowLegacySessionIDPrefix(cfg.AllowLegacySessionIDPrefix)
	} else {
		// Keep Emitter and caller-supplied SessionTracker in lockstep so
		// steps, usage, and session_meta always resolve to the same key.
		cfg.MaxSessionIDBytes = sessions.MaxSessionIDBytes()
		if cfg.AllowLegacySessionIDPrefix {
			sessions.SetAllowLegacySessionIDPrefix(true)
		} else {
			cfg.AllowLegacySessionIDPrefix = sessions.AllowLegacySessionIDPrefix()
		}
	}
	return &Emitter{
		cfg:                 cfg,
		emit:                emit,
		dedupe:              dedupe,
		sessions:            sessions,
		lastValidatedStepID: make(map[string]int),
		emittedMeta:         make(map[string]bool),
	}, nil
}

// Dedupe returns the Emitter's run-wide DedupeGuard.
func (e *Emitter) Dedupe() *DedupeGuard { return e.dedupe }

// Sessions returns the Emitter's run-wide SessionTracker.
func (e *Emitter) Sessions() *SessionTracker { return e.sessions }

// resolveEmittedSID verifies that sid is an already-ensured normalized
// Session.SessionID (returned by Sessions().Ensure). It does not fall back to
// re-hashing raw IDs so a raw "h:..." ID can never be misattributed to another
// session. Only when OnUnensuredSession is explicitly configured (e.g. legacy
// deferred-Ensure converters) is an un-ensured ID normalized on the fly.
func (e *Emitter) resolveEmittedSID(sid, recordType string) (string, error) {
	if e.sessions != nil && e.sessions.getNormalized(sid) != nil {
		return sid, nil
	}
	if e.cfg.OnUnensuredSession != nil {
		normSID := normalizeSessionID(sid, e.cfg.MaxSessionIDBytes, e.cfg.AllowLegacySessionIDPrefix)
		if err := e.cfg.OnUnensuredSession(normSID, recordType); err != nil {
			return "", err
		}
		return normSID, nil
	}
	return "", fmt.Errorf("kit.Emitter: session %q was not registered via Sessions().Ensure before emitting %s (pass Session.SessionID returned by Ensure)", sid, recordType)
}

func (e *Emitter) resolveMetaSID(sid string) string {
	if e.sessions != nil && e.sessions.getNormalized(sid) != nil {
		return sid
	}
	return normalizeSessionID(sid, e.cfg.MaxSessionIDBytes, e.cfg.AllowLegacySessionIDPrefix)
}

func (e *Emitter) recordDegraded(normSID string) {
	if e.cfg.OnDegraded != nil {
		e.cfg.OnDegraded(normSID)
		return
	}
	if sess := e.sessions.getNormalized(normSID); sess != nil {
		sess.DegradedRecords++
	}
}

func (e *Emitter) recordParseError(normSID, msg string) {
	if e.cfg.OnParseError != nil {
		e.cfg.OnParseError(normSID, msg)
		return
	}
	if sess := e.sessions.getNormalized(normSID); sess != nil {
		sess.RecordParseError(msg)
	}
}

func (e *Emitter) recordDuplicateUsage(normSID string) {
	if e.cfg.OnDuplicateUsage != nil {
		e.cfg.OnDuplicateUsage(normSID)
		return
	}
	if sess := e.sessions.getNormalized(normSID); sess != nil {
		sess.DuplicateUsageSkipped++
	}
}

func (e *Emitter) recordUsageEmitted(normSID string) {
	if e.cfg.OnUsageEmitted != nil {
		e.cfg.OnUsageEmitted(normSID)
		return
	}
	if sess := e.sessions.getNormalized(normSID); sess != nil {
		sess.UsageEmitted++
	}
}

// EmitStep routes an ATIF step through EmitRecord.
func (e *Emitter) EmitStep(sessionID string, step *atifv18.Step) error {
	return e.EmitRecord(convert.Record{
		Type:      convert.RecordTypeATIFStep,
		SessionID: sessionID,
		ATIFStep:  step,
	})
}

// EmitUsage routes a usage_record through EmitRecord.
func (e *Emitter) EmitUsage(rec telemetrycontract.UsageRecordInput) error {
	recCopy := rec
	return e.EmitRecord(convert.Record{
		Type:  convert.RecordTypeUsage,
		Usage: &recCopy,
	})
}

// EmitSessionMeta routes a session_meta through EmitRecord.
func (e *Emitter) EmitSessionMeta(meta *convert.SessionMeta) error {
	return e.EmitRecord(convert.Record{
		Type:        convert.RecordTypeSessionMeta,
		SessionMeta: meta,
	})
}

// EmitAllSessionMeta emits exactly one aggregated session_meta per session in
// the SessionTracker in deterministic first-seen order.
func (e *Emitter) EmitAllSessionMeta(fallbackAgentVersion string, defaultZeroStatKeys []string) error {
	for _, sess := range e.sessions.Sessions() {
		s := sess
		if sess.ParseErrors > 0 && sess.FirstParseError != "" {
			sessCopy := *sess
			sessCopy.FirstParseError = SanitizeParseError(sess.FirstParseError, e.cfg.WorkDir)
			s = &sessCopy
		}
		meta := BuildSessionMeta(s, e.cfg.AgentName, e.cfg.ParserVersion, fallbackAgentVersion, defaultZeroStatKeys)
		if err := e.EmitSessionMeta(meta); err != nil {
			return err
		}
	}
	return nil
}

// EmitRecord is the single emit choke point for every usage_record, atif_step,
// and session_meta leaving a converter. It enforces wire-form validity for
// every record type (normal, degraded, and minimal fallback) against the same
// L1 validators and 1 MiB cap used by the convert job.
func (e *Emitter) EmitRecord(rec convert.Record) error {
	switch rec.Type {
	case convert.RecordTypeATIFStep:
		if rec.ATIFStep == nil {
			return nil
		}
		normSID, err := e.resolveEmittedSID(rec.SessionID, convert.RecordTypeATIFStep)
		if err != nil {
			return err
		}
		rec.SessionID = normSID
		if sess := e.sessions.getNormalized(normSID); sess != nil && sess.IndexOnly {
			sess.SuppressedSteps++
			return nil
		}
		prevStepID := e.lastValidatedStepID[normSID]
		expectedStepID := prevStepID + 1
		if expectedStepID > math.MaxInt32 {
			e.recordParseError(normSID, "dropped atif_step: step_id exceeded int32 maximum")
			e.recordDegraded(normSID)
			return nil
		}

		// Copy step struct before any repair/truncation; enforce sequential
		// 1-based step_id per session so the convert job never drops steps.
		stepCopy := *rec.ATIFStep
		rec.ATIFStep = &stepCopy
		degraded := false
		if rec.ATIFStep.StepID != expectedStepID {
			rec.ATIFStep.StepID = expectedStepID
			degraded = true
		}

		line, err := EnforceStepEnvelopeBudget(normSID, rec.ATIFStep, e.cfg.MaxLineBytes, e.cfg.MaxIdentifierBytes)
		if err != nil || len(line) > e.cfg.MaxLineBytes || convert.ValidateRecordLine(convert.RecordTypeATIFStep, line, e.cfg.Harness, prevStepID) != nil {
			rec.ATIFStep = degradeATIFStep(rec.ATIFStep, prevStepID, e.cfg.MaxIdentifierBytes)
			degraded = true
			line, err = convert.MarshalRecord(rec)
			if err != nil || len(line) > e.cfg.MaxLineBytes || convert.ValidateRecordLine(convert.RecordTypeATIFStep, line, e.cfg.Harness, prevStepID) != nil {
				rec.ATIFStep = minimalATIFStep(expectedStepID, prevStepID, rec.ATIFStep.Source)
				line, err = convert.MarshalRecord(rec)
				if err != nil || len(line) > e.cfg.MaxLineBytes || convert.ValidateRecordLine(convert.RecordTypeATIFStep, line, e.cfg.Harness, prevStepID) != nil {
					e.recordParseError(normSID, "dropped atif_step: minimal fallback failed validation")
					e.recordDegraded(normSID)
					return nil
				}
			}
		}
		if degraded {
			e.recordDegraded(normSID)
		}
		e.lastValidatedStepID[normSID] = rec.ATIFStep.StepID
		return e.emit(rec)

	case convert.RecordTypeUsage:
		if rec.Usage == nil {
			return nil
		}
		u := *rec.Usage
		normSID, err := e.resolveEmittedSID(u.SessionID, convert.RecordTypeUsage)
		if err != nil {
			return err
		}
		u.SessionID = normSID
		// Normalize dedupe_key to wire UTF-8 form and hash once so keys
		// differing only in invalid UTF-8 bytes cannot create wire duplicates.
		u.DedupeKey = sanitizeUTF8(u.DedupeKey)
		origHash := HashKey16(u.DedupeKey)
		if e.dedupe.HasHash(origHash) {
			e.recordDuplicateUsage(normSID)
			return nil
		}
		rec.Usage = &u
		line, err := convert.MarshalRecord(rec)
		if err == nil && len(line) <= e.cfg.MaxLineBytes {
			if _, strippedDims, vErr := telemetrycontract.ValidateUsageRecordLine(line, e.cfg.Harness); vErr == nil && strippedDims == 0 {
				e.dedupe.CheckAndMarkHash(origHash)
				e.recordUsageEmitted(normSID)
				return e.emit(rec)
			}
		}
		// Degrade invalid or oversized usage_record and validate the encoded
		// wire line before emitting, falling back to a minimal form if needed.
		degraded, ok := e.degradeUsageRecord(u)
		if !ok {
			e.recordParseError(normSID, "dropped usage_record without valid timestamp during degradation")
			e.recordDegraded(normSID)
			return nil
		}
		rec.Usage = &degraded
		line, err = convert.MarshalRecord(rec)
		if err != nil || len(line) > e.cfg.MaxLineBytes || convert.ValidateRecordLine(convert.RecordTypeUsage, line, e.cfg.Harness, 0) != nil {
			minimal := e.minimalUsageRecord(degraded)
			rec.Usage = &minimal
			line, err = convert.MarshalRecord(rec)
			if err != nil || len(line) > e.cfg.MaxLineBytes || convert.ValidateRecordLine(convert.RecordTypeUsage, line, e.cfg.Harness, 0) != nil {
				e.recordParseError(normSID, "dropped usage_record: minimal fallback failed validation")
				e.recordDegraded(normSID)
				return nil
			}
		}
		e.dedupe.CheckAndMarkHash(origHash)
		if rec.Usage.DedupeKey != u.DedupeKey {
			e.dedupe.CheckAndMarkHash(HashKey16(rec.Usage.DedupeKey))
		}
		e.recordDegraded(normSID)
		e.recordUsageEmitted(normSID)
		return e.emit(rec)

	case convert.RecordTypeSessionMeta:
		if rec.SessionMeta == nil {
			return nil
		}
		m := *rec.SessionMeta
		normSID := e.resolveMetaSID(m.SessionID)
		m.SessionID = normSID
		if e.emittedMeta[normSID] {
			return fmt.Errorf("kit.Emitter: duplicate session_meta for session %q (call EmitAllSessionMeta once at end of run)", normSID)
		}
		e.sanitizeSessionMetaParseError(&m)
		rec.SessionMeta = &m
		line, err := convert.MarshalRecord(rec)
		if err != nil || len(line) > e.cfg.MaxLineBytes || convert.ValidateRecordLine(convert.RecordTypeSessionMeta, line, e.cfg.Harness, 0) != nil {
			degraded := e.degradeSessionMeta(m)
			rec.SessionMeta = &degraded
			line, err = convert.MarshalRecord(rec)
			if err != nil || len(line) > e.cfg.MaxLineBytes || convert.ValidateRecordLine(convert.RecordTypeSessionMeta, line, e.cfg.Harness, 0) != nil {
				minimal := e.minimalSessionMeta(degraded)
				rec.SessionMeta = &minimal
				line, err = convert.MarshalRecord(rec)
				var failErr error
				if err != nil {
					failErr = err
				} else if len(line) > e.cfg.MaxLineBytes {
					failErr = fmt.Errorf("encoded line %d bytes exceeds max %d", len(line), e.cfg.MaxLineBytes)
				} else if vErr := convert.ValidateRecordLine(convert.RecordTypeSessionMeta, line, e.cfg.Harness, 0); vErr != nil {
					failErr = vErr
				}
				if failErr != nil {
					return fmt.Errorf("kit.Emitter: session_meta %q failed validation even after minimal fallback: %w", normSID, failErr)
				}
			}
		}
		e.emittedMeta[rec.SessionMeta.SessionID] = true
		return e.emit(rec)

	default:
		return e.emit(rec)
	}
}

// jsonEncodedRuneLen returns the exact number of bytes Go's encoding/json
// writes for a single rune (including HTML escaping of <, >, & and U+2028/2029).
func jsonEncodedRuneLen(r rune) int {
	if r < 0x20 {
		switch r {
		case '\b', '\f', '\n', '\r', '\t':
			return 2
		default:
			return 6 // \u00xx
		}
	}
	switch r {
	case '"', '\\':
		return 2
	case '<', '>', '&':
		return 6 // \u003c, \u003e, \u0026
	case '\u2028', '\u2029':
		return 6 // \u2028, \u2029
	default:
		if r == utf8.RuneError {
			return 3
		}
		return utf8.RuneLen(r)
	}
}

// JSONEncodedStringLen computes the exact byte length of json.Marshal(s)
// (including surrounding quotes) in O(len(s)) time with zero allocations.
func JSONEncodedStringLen(s string) int {
	n := 2 // surrounding quotes
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b < 0x20 {
				if b == '\b' || b == '\f' || b == '\n' || b == '\r' || b == '\t' {
					n += 2
				} else {
					n += 6
				}
			} else if b == '"' || b == '\\' {
				n += 2
			} else if b == '<' || b == '>' || b == '&' {
				n += 6
			} else {
				n++
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			n += 6 // encoding/json writes invalid UTF-8 byte as \ufffd
		} else if r == '\u2028' || r == '\u2029' {
			n += 6
		} else {
			n += size
		}
		i += size
	}
	return n
}

// TruncateToEncodedBudget truncates s on a UTF-8 rune boundary so that
// JSONEncodedStringLen(result) <= maxEncodedBytes, appending TruncationMarker
// when truncated. Runs in O(len(s)) time with at most one string allocation.
func TruncateToEncodedBudget(s string, maxEncodedBytes int) (string, bool) {
	if JSONEncodedStringLen(s) <= maxEncodedBytes {
		return s, false
	}
	markerEnc := JSONEncodedStringLen(TruncationMarker) - 2 // without quotes
	budget := maxEncodedBytes - 2 - markerEnc               // inner bytes before marker
	if budget <= 0 {
		return TruncationMarker, true
	}
	used := 0
	cut := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		var cost int
		if r == utf8.RuneError && size == 1 {
			cost = 6
		} else {
			cost = jsonEncodedRuneLen(r)
		}
		if used+cost > budget {
			break
		}
		used += cost
		cut = i + size
		i += size
	}
	return s[:cut] + TruncationMarker, true
}

// ApproxJSONValueEncodedLen computes a deterministic upper-bound estimate of
// the JSON-encoded byte length of an arbitrary decoded JSON value without
// marshalling the whole structure. Map keys are visited in sorted order and
// every return value is clamped to limit+1 so the result is completely
// independent of Go's randomized map iteration order.
func ApproxJSONValueEncodedLen(v any, limit int) int {
	if limit <= 0 {
		return 1
	}
	clamp := func(n int) int {
		if n > limit {
			return limit + 1
		}
		return n
	}
	switch x := v.(type) {
	case nil:
		return clamp(4)
	case bool:
		return clamp(5)
	case string:
		if len(x) > limit {
			return limit + 1
		}
		return clamp(JSONEncodedStringLen(x))
	case json.Number:
		return clamp(len(x))
	case float64:
		return clamp(16)
	case int:
		return clamp(12)
	case int64:
		return clamp(20)
	case []any:
		n := 2
		for _, item := range x {
			if n > limit {
				return limit + 1
			}
			n += ApproxJSONValueEncodedLen(item, limit-n) + 1
		}
		return clamp(n)
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		n := 2
		for _, k := range keys {
			if n > limit {
				return limit + 1
			}
			n += JSONEncodedStringLen(k) + 2
			if n > limit {
				return limit + 1
			}
			n += ApproxJSONValueEncodedLen(x[k], limit-n)
		}
		return clamp(n)
	default:
		return clamp(32)
	}
}

// EnforceStepEnvelopeBudget guarantees that the full JSONL atif_step envelope
// (`{"type":"atif_step","session_id":"...","step":...}`) fits within maxBytes
// while preserving step.Metrics and step.Metrics.Extra intact, returning the
// final encoded envelope bytes.
//
// Shrinking is O(fields) using zero-allocation encoded-byte accounting and
// single-pass water-filling truncation, performing only one confirming
// full-envelope marshal rather than re-marshalling per iteration.
func EnforceStepEnvelopeBudget(sessionID string, step *atifv18.Step, maxBytes, maxIdentifierBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = telemetrycontract.MaxNormalizerLineBytes
	}
	if maxIdentifierBytes <= 0 {
		maxIdentifierBytes = DefaultMaxIdentifierBytes
	}
	marshalEnvelope := func() ([]byte, error) {
		return convert.MarshalRecord(convert.Record{
			Type:      convert.RecordTypeATIFStep,
			SessionID: sessionID,
			ATIFStep:  step,
		})
	}

	// Compute encoded sizes of all variable fields in O(fields) without
	// allocating or marshalling the full envelope.
	fixedEst := 512 + JSONEncodedStringLen(sessionID)
	if step.ModelName != nil {
		fixedEst += JSONEncodedStringLen(*step.ModelName)
	}
	if step.Extra != nil {
		fixedEst += ApproxJSONValueEncodedLen(step.Extra, maxBytes)
	}
	if step.Metrics != nil {
		fixedEst += 512
		if step.Metrics.Extra != nil {
			fixedEst += ApproxJSONValueEncodedLen(step.Metrics.Extra, maxBytes)
		}
	}

	msgLen := 0
	if !step.Message.IsParts {
		msgLen = JSONEncodedStringLen(step.Message.Text)
	}
	reasonLen := 0
	if step.ReasoningContent != nil {
		reasonLen = JSONEncodedStringLen(*step.ReasoningContent)
	}

	argLens := make([]int, len(step.ToolCalls))
	toolHeaderSum := 0
	argSum := 0
	for i := range step.ToolCalls {
		tc := &step.ToolCalls[i]
		toolHeaderSum += 64 + JSONEncodedStringLen(tc.ToolCallID) + JSONEncodedStringLen(tc.FunctionName)
		al := ApproxJSONValueEncodedLen(tc.Arguments, maxBytes)
		argLens[i] = al
		argSum += al
	}

	var obsLens []int
	obsHeaderSum := 0
	obsSum := 0
	if step.Observation != nil {
		obsLens = make([]int, len(step.Observation.Results))
		for i := range step.Observation.Results {
			res := &step.Observation.Results[i]
			obsHeaderSum += 96
			if res.SourceCallID != nil {
				obsHeaderSum += JSONEncodedStringLen(*res.SourceCallID)
			}
			if res.Content != nil && !res.Content.IsParts {
				ol := JSONEncodedStringLen(res.Content.Text)
				obsLens[i] = ol
				obsSum += ol
			}
		}
	}

	runningTotal := fixedEst + msgLen + reasonLen + toolHeaderSum + argSum + obsHeaderSum + obsSum

	// Fast path: when our conservative estimate fits, marshal once and return.
	if runningTotal <= maxBytes {
		b, err := marshalEnvelope()
		if err == nil && len(b) <= maxBytes {
			return b, nil
		}
	}

	markTruncated := func() {
		step.Extra = EnsureExtraMap(step.Extra)
		step.Extra["truncated"] = true
	}

	// Reserve headroom for JSON framing, extra keys, and metrics.
	const safetyMargin = 16 << 10
	targetBytes := maxBytes - safetyMargin
	if targetBytes < 4096 {
		targetBytes = maxBytes / 2
	}

	// Phase 1: replace oversized tool_call arguments (> 256 encoded bytes) in
	// one pass, updating runningTotal arithmetically.
	if runningTotal > targetBytes && len(step.ToolCalls) > 0 {
		for i := range step.ToolCalls {
			if _, already := step.ToolCalls[i].Arguments["_truncated"]; already {
				continue
			}
			if argLens[i] > 256 {
				origBytes := argLens[i]
				if origBytes <= maxBytes {
					if ab, err := json.Marshal(step.ToolCalls[i].Arguments); err == nil {
						origBytes = len(ab)
					}
				}
				step.ToolCalls[i].Arguments = map[string]any{
					"_truncated":      true,
					"_original_bytes": origBytes,
				}
				const replacementLen = 48
				runningTotal -= argLens[i] - replacementLen
				argLens[i] = replacementLen
				markTruncated()
			}
		}
	}

	// Phase 2: shrink text fields (message, reasoning_content, observations)
	// in a single O(fields) water-filling pass using zero-alloc encoded budgets.
	if runningTotal > targetBytes {
		type textRef struct {
			kind string
			idx  int
			size int
		}
		var refs []textRef
		textSum := 0
		minFieldEnc := len(TruncationMarker) + 32
		if !step.Message.IsParts && msgLen > minFieldEnc {
			refs = append(refs, textRef{kind: "msg", size: msgLen})
			textSum += msgLen
		}
		if step.ReasoningContent != nil && reasonLen > minFieldEnc {
			refs = append(refs, textRef{kind: "reason", size: reasonLen})
			textSum += reasonLen
		}
		if step.Observation != nil {
			for i, ol := range obsLens {
				if ol > minFieldEnc {
					refs = append(refs, textRef{kind: "obs", idx: i, size: ol})
					textSum += ol
				}
			}
		}

		if len(refs) > 0 {
			sizes := make([]int, len(refs))
			for i, ref := range refs {
				sizes[i] = ref.size
			}
			nonTextTotal := runningTotal - textSum
			textBudget := targetBytes - nonTextTotal
			capPerField := computeWaterFillCap(sizes, textBudget, minFieldEnc)
			for _, ref := range refs {
				if ref.size <= capPerField {
					continue
				}
				switch ref.kind {
				case "msg":
					trimmed, _ := TruncateToEncodedBudget(step.Message.Text, capPerField)
					newLen := JSONEncodedStringLen(trimmed)
					step.Message = atifv18.TextMessage(trimmed)
					runningTotal -= ref.size - newLen
					markTruncated()
				case "reason":
					trimmed, _ := TruncateToEncodedBudget(*step.ReasoningContent, capPerField)
					newLen := JSONEncodedStringLen(trimmed)
					step.ReasoningContent = &trimmed
					runningTotal -= ref.size - newLen
					markTruncated()
				case "obs":
					c := step.Observation.Results[ref.idx].Content
					trimmed, _ := TruncateToEncodedBudget(c.Text, capPerField)
					newLen := JSONEncodedStringLen(trimmed)
					mc := atifv18.TextMessage(trimmed)
					step.Observation.Results[ref.idx].Content = &mc
					step.Observation.Results[ref.idx].Extra = EnsureExtraMap(step.Observation.Results[ref.idx].Extra)
					step.Observation.Results[ref.idx].Extra["truncated"] = true
					runningTotal -= ref.size - newLen
					markTruncated()
				}
			}
		}
	}

	// Phase 3: drop excess tool calls (and matching observations) from the tail
	// arithmetically if count-driven overhead still exceeds targetBytes.
	if runningTotal > targetBytes && len(step.ToolCalls) > 0 {
		droppedTotal := 0
		if step.Extra != nil {
			if existing, ok := step.Extra["truncated_tool_calls"].(int); ok {
				droppedTotal = existing
			}
		}
		for len(step.ToolCalls) > 0 && runningTotal > targetBytes {
			idx := len(step.ToolCalls) - 1
			tc := step.ToolCalls[idx]
			runningTotal -= 64 + JSONEncodedStringLen(tc.ToolCallID) + JSONEncodedStringLen(tc.FunctionName) + argLens[idx]
			step.ToolCalls = step.ToolCalls[:idx]
			droppedTotal++
		}
		filterObservationsToToolCalls(step)
		markTruncated()
		step.Extra["truncated_tool_calls"] = droppedTotal
	}

	// Single confirming full-envelope marshal.
	b, err := marshalEnvelope()
	if err == nil && len(b) <= maxBytes {
		return b, nil
	}

	// Stage 3 fallback: replace bulky content and non-essential extras with
	// compact markers while preserving step.Metrics and step.Metrics.Extra.
	step.Message = atifv18.TextMessage(FallbackTruncatedStepMarker)
	step.ReasoningContent = nil
	if len(step.ToolCalls) > 0 {
		droppedTotal := len(step.ToolCalls)
		if step.Extra != nil {
			if existing, ok := step.Extra["truncated_tool_calls"].(int); ok {
				droppedTotal += existing
			}
		}
		step.ToolCalls = nil
		step.Observation = nil
		step.Extra = EnsureExtraMap(step.Extra)
		step.Extra["truncated_tool_calls"] = droppedTotal
	} else {
		step.Observation = nil
	}
	if step.ModelName != nil {
		m := CapIdentifier(*step.ModelName, maxIdentifierBytes)
		step.ModelName = &m
	}
	cleanExtra := map[string]any{"truncated": true}
	if step.Extra != nil {
		if dt, ok := step.Extra["truncated_tool_calls"]; ok {
			cleanExtra["truncated_tool_calls"] = dt
		}
		if step.Source == "user" {
			cleanExtra["scion"] = map[string]any{"scion_input_channel": "unknown"}
		}
	}
	step.Extra = cleanExtra
	return marshalEnvelope()
}

// computeWaterFillCap returns the largest per-field byte cap >= minCap such
// that sum(min(size, cap)) <= budget, preserving small fields intact while
// fairly shrinking large ones.
func computeWaterFillCap(sizes []int, budget, minCap int) int {
	if len(sizes) == 0 || budget <= len(sizes)*minCap {
		return minCap
	}
	sorted := make([]int, len(sizes))
	copy(sorted, sizes)
	sort.Ints(sorted)

	remBudget := budget
	for i, sz := range sorted {
		remaining := len(sorted) - i
		fair := remBudget / remaining
		if sz <= fair {
			remBudget -= sz
			continue
		}
		if fair < minCap {
			return minCap
		}
		return fair
	}
	return sorted[len(sorted)-1]
}

func filterObservationsToToolCalls(step *atifv18.Step) {
	if step.Observation == nil {
		return
	}
	if len(step.ToolCalls) == 0 {
		step.Observation = nil
		return
	}
	allowed := make(map[string]struct{}, len(step.ToolCalls))
	for _, tc := range step.ToolCalls {
		allowed[tc.ToolCallID] = struct{}{}
	}
	kept := step.Observation.Results[:0]
	for _, res := range step.Observation.Results {
		if res.SourceCallID != nil {
			if _, ok := allowed[*res.SourceCallID]; !ok {
				continue
			}
		}
		kept = append(kept, res)
	}
	if len(kept) == 0 {
		step.Observation = nil
		return
	}
	step.Observation.Results = kept
}

func normalizeStepSource(src string) string {
	switch src {
	case "system", "user", "agent":
		return src
	default:
		return "agent"
	}
}

func degradeATIFStep(orig *atifv18.Step, prevStepID, maxIdentifierBytes int) *atifv18.Step {
	stepID := prevStepID + 1
	src := normalizeStepSource(orig.Source)
	extra := map[string]any{"degraded": true}
	if src == "user" {
		extra["scion"] = map[string]any{"scion_input_channel": "unknown"}
	}
	out := &atifv18.Step{
		StepID:  stepID,
		Source:  src,
		Message: atifv18.TextMessage(DegradedStepMarker),
		Extra:   extra,
	}
	if orig.Timestamp != nil {
		if ts := NormalizeTimestampStrict(*orig.Timestamp); ts != "" {
			out.Timestamp = &ts
		}
	}
	if src == "agent" {
		if orig.ModelName != nil && *orig.ModelName != "" {
			m := CapIdentifier(*orig.ModelName, maxIdentifierBytes)
			out.ModelName = &m
		}
		if orig.Metrics != nil {
			out.Metrics = sanitizeATIFMetrics(orig.Metrics, maxIdentifierBytes)
			calls := 1
			if orig.LLMCallCount != nil && *orig.LLMCallCount >= 1 {
				calls = *orig.LLMCallCount
			}
			out.LLMCallCount = &calls
		} else if orig.LLMCallCount != nil && *orig.LLMCallCount >= 0 {
			calls := *orig.LLMCallCount
			out.LLMCallCount = &calls
		}
	}
	return out
}

func minimalATIFStep(stepID, prevStepID int, src string) *atifv18.Step {
	if stepID <= prevStepID {
		stepID = prevStepID + 1
	}
	src = normalizeStepSource(src)
	extra := map[string]any{"degraded": true}
	if src == "user" {
		extra["scion"] = map[string]any{"scion_input_channel": "unknown"}
	}
	return &atifv18.Step{
		StepID:  stepID,
		Source:  src,
		Message: atifv18.TextMessage(DegradedStepMarker),
		Extra:   extra,
	}
}

func extractNonNegInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		if x >= 0 {
			return x, true
		}
	case int:
		if x >= 0 {
			return int64(x), true
		}
	case json.Number:
		if n, err := strconv.ParseInt(x.String(), 10, 64); err == nil && n >= 0 {
			return n, true
		}
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) && x >= 0 && x == math.Trunc(x) && x <= float64(math.MaxInt64) {
			return int64(x), true
		}
	}
	return 0, false
}

func sanitizeATIFMetrics(orig *atifv18.Metrics, maxIdentifierBytes int) *atifv18.Metrics {
	if orig == nil {
		return nil
	}
	m := &atifv18.Metrics{
		PromptTokens:     NonNegPtr(orig.PromptTokens),
		CompletionTokens: NonNegPtr(orig.CompletionTokens),
		CachedTokens:     NonNegPtr(orig.CachedTokens),
	}
	if orig.CostUSD != nil && !math.IsNaN(*orig.CostUSD) && !math.IsInf(*orig.CostUSD, 0) && *orig.CostUSD >= 0 {
		v := *orig.CostUSD
		m.CostUSD = &v
	}
	if orig.Extra != nil {
		if scionRaw, ok := orig.Extra["scion"].(map[string]any); ok {
			scion := map[string]any{}
			for _, k := range []string{"input", "output", "cache_read", "cache_write", "cache_write_1h", "reasoning"} {
				if v, ok := extractNonNegInt64(scionRaw[k]); ok {
					scion[k] = v
				}
			}
			if v, ok := scionRaw["input_derivation"].(string); ok && (v == telemetrycontract.InputDerivationReported || v == telemetrycontract.InputDerivationDerived) {
				scion["input_derivation"] = v
			}
			if v, ok := scionRaw["token_status"].(string); ok && telemetrycontract.ValidTokenStatus(v) {
				scion["token_status"] = v
			}
			for _, k := range []string{"service_tier", "dedupe_key", "native_request_id"} {
				if v, ok := scionRaw[k].(string); ok && v != "" {
					scion[k] = CapIdentifier(v, maxIdentifierBytes)
				}
			}
			if len(scion) > 0 {
				m.Extra = map[string]any{"scion": scion}
			}
		}
	}
	return m
}

func (e *Emitter) degradeUsageRecord(orig telemetrycontract.UsageRecordInput) (out telemetrycontract.UsageRecordInput, ok bool) {
	eventTS := NormalizeTimestampStrict(orig.EventTS)
	if eventTS == "" {
		// Never fabricate a synthetic timestamp on usage_record.
		return telemetrycontract.UsageRecordInput{}, false
	}
	maxID := e.cfg.MaxIdentifierBytes
	reqID := ""
	if e.cfg.ShapeGateRequestID != nil {
		cand := sanitizeUTF8(e.cfg.ShapeGateRequestID(orig.NativeRequestIDRaw))
		if len(cand) <= maxID {
			reqID = cand
		}
	}
	out = telemetrycontract.UsageRecordInput{
		SessionID:          orig.SessionID,
		NativeRequestIDRaw: reqID,
		DedupeKey:          orig.DedupeKey,
		EventTS:            eventTS,
		Model:              CapIdentifier(orig.Model, maxID),
		ModelSource:        orig.ModelSource,
		ServiceTier:        CapIdentifier(orig.ServiceTier, maxID),
		Status:             orig.Status,
		Calls:              orig.Calls,
		Input:              NonNegPtr(orig.Input),
		Output:             NonNegPtr(orig.Output),
		CacheRead:          NonNegPtr(orig.CacheRead),
		CacheWrite:         NonNegPtr(orig.CacheWrite),
		CacheWrite1h:       NonNegPtr(orig.CacheWrite1h),
		Reasoning:          NonNegPtr(orig.Reasoning),
		InputDerivation:    orig.InputDerivation,
		TokenStatus:        orig.TokenStatus,
		ReportedCostMicros: NonNegPtr(orig.ReportedCostMicros),
		IsSubagent:         orig.IsSubagent,
		SubagentID:         CapIdentifier(orig.SubagentID, maxID),
	}
	if out.ReportedCostMicros != nil {
		out.ReportedCostCurrency = CapIdentifier(orig.ReportedCostCurrency, 32)
		out.ReportedCostSource = CapIdentifier(orig.ReportedCostSource, 64)
	}
	if out.Calls < 1 {
		out.Calls = 1
	}
	if out.Status != telemetrycontract.UsageRecordStatusOK && out.Status != telemetrycontract.UsageRecordStatusError {
		out.Status = telemetrycontract.UsageRecordStatusError
	}
	if !telemetrycontract.ValidTokenStatus(out.TokenStatus) {
		out.TokenStatus = telemetrycontract.TokenStatusMalformed
	}
	if out.InputDerivation != "" && out.InputDerivation != telemetrycontract.InputDerivationReported && out.InputDerivation != telemetrycontract.InputDerivationDerived {
		out.InputDerivation = ""
	}
	if out.ModelSource != "" && out.ModelSource != telemetrycontract.ModelSourceEvent && out.ModelSource != telemetrycontract.ModelSourceConfigured && out.ModelSource != telemetrycontract.ModelSourceUnknown {
		out.ModelSource = telemetrycontract.ModelSourceUnknown
	}
	// Ensure context_input_total (input + cache_read + cache_write) cannot overflow int64.
	if out.Input != nil && out.CacheRead != nil && *out.Input > math.MaxInt64-*out.CacheRead {
		out.CacheRead = nil
	}
	sumIR := PtrVal(out.Input) + PtrVal(out.CacheRead)
	if out.CacheWrite != nil && sumIR > math.MaxInt64-*out.CacheWrite {
		out.CacheWrite = nil
	}
	prefix := e.cfg.Harness + ":"
	if !strings.HasPrefix(out.DedupeKey, prefix) || len(out.DedupeKey) <= len(prefix) || len(out.DedupeKey) > maxID*3 {
		candidate := prefix + "h:" + SHA256Hex16(orig.DedupeKey)
		out.DedupeKey = e.dedupe.AllocateUnique(candidate)
	}
	return out, true
}

// minimalUsageRecord strips optional string metadata while keeping token
// metrics, status, calls, event_ts, session_id, and dedupe_key intact so a
// degraded usage line can never exceed MaxLineBytes or fail validation.
func (e *Emitter) minimalUsageRecord(deg telemetrycontract.UsageRecordInput) telemetrycontract.UsageRecordInput {
	key := deg.DedupeKey
	prefix := e.cfg.Harness + ":"
	if !strings.HasPrefix(key, prefix) || len(key) <= len(prefix) || len(key) > e.cfg.MaxIdentifierBytes*3 {
		key = e.dedupe.AllocateUnique(prefix + "h:" + SHA256Hex16(deg.DedupeKey))
	}
	return telemetrycontract.UsageRecordInput{
		SessionID:   deg.SessionID,
		DedupeKey:   key,
		EventTS:     deg.EventTS,
		Status:      deg.Status,
		Calls:       deg.Calls,
		Input:       deg.Input,
		Output:      deg.Output,
		CacheRead:   deg.CacheRead,
		CacheWrite:  deg.CacheWrite,
		TokenStatus: telemetrycontract.TokenStatusMalformed,
	}
}

func (e *Emitter) defaultDegradedRelPath(origRelPath string) string {
	if e.cfg.DefaultDegradedRelPath != nil {
		return e.cfg.DefaultDegradedRelPath(origRelPath)
	}
	tag := "h-" + SHA256Hex16(origRelPath)
	if spec, ok := telemetrycontract.HarnessTrajectorySpecFor(e.cfg.Harness); ok && len(spec.Rules) > 0 {
		rule := spec.Rules[0]
		if rule.PathPattern != "" {
			// Replace glob wildcards with deterministic hash tag so the path
			// matches rule.PathPattern under path.Match.
			filled := strings.ReplaceAll(rule.PathPattern, "*", tag)
			return rule.Root + "/" + filled
		}
		return fmt.Sprintf("%s/-degraded/%s%s", rule.Root, tag, rule.Suffix)
	}
	return fmt.Sprintf(".%s/-degraded/%s.jsonl", e.cfg.Harness, tag)
}

func (e *Emitter) degradeSessionMeta(orig convert.SessionMeta) convert.SessionMeta {
	maxID := e.cfg.MaxIdentifierBytes
	sid := orig.SessionID
	relPath := sanitizeUTF8(orig.NativeRelativePath)
	if err := telemetrycontract.ValidateTrajectoryRelativePath(e.cfg.Harness, relPath); err != nil || len(relPath) > 4096 {
		relPath = e.defaultDegradedRelPath(relPath)
	}
	ver := CapIdentifier(orig.Agent.Version, maxID)
	if ver == "" {
		ver = "unknown"
	}
	var modelPtr *string
	if orig.Agent.ModelName != nil && *orig.Agent.ModelName != "" {
		m := CapIdentifier(*orig.Agent.ModelName, maxID)
		modelPtr = &m
	}
	var parentPtr *string
	isSub := orig.IsSubagent
	if isSub {
		p := ""
		if orig.ParentSessionID != nil {
			p = CapIdentifier(*orig.ParentSessionID, maxID)
		}
		if p == "" {
			p = "unknown"
		}
		parentPtr = &p
	}

	degradedCount := 1
	if orig.Stats != nil {
		if existing, ok := orig.Stats["degraded_records"].(int); ok {
			degradedCount = existing + 1
		}
	}
	compactStats := map[string]any{
		"degraded_records": degradedCount,
	}
	if orig.Stats != nil {
		// Preserve compact scalar integer/bool counters while dropping huge
		// attacker-sized blobs so stats always stays << MaxSessionMetaStatsBytes.
		keys := make([]string, 0, len(orig.Stats))
		for k := range orig.Stats {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		copied := 0
		for _, k := range keys {
			if copied >= 64 {
				break
			}
			if k == "degraded_records" || k == "parse_error" || len(k) > 64 {
				continue
			}
			switch v := orig.Stats[k].(type) {
			case int, int64, bool:
				compactStats[k] = v
				copied++
			case string:
				if len(v) <= 128 {
					compactStats[k] = v
					copied++
				}
			}
		}
		if pe, ok := orig.Stats["parse_error"].(map[string]any); ok {
			cnt, _ := pe["count"].(int)
			fe, _ := pe["first_error"].(string)
			fe = SanitizeParseError(fe, e.cfg.WorkDir)
			compactStats["parse_error"] = map[string]any{
				"count":       cnt,
				"first_error": TruncateRunes(fe, MaxParseErrorFirstErrorRunes),
			}
		}
	}

	return convert.SessionMeta{
		SessionID:          sid,
		NativeRelativePath: relPath,
		Agent: atifv18.Agent{
			Name:      e.cfg.AgentName,
			Version:   ver,
			ModelName: modelPtr,
			Extra: map[string]any{
				"scion": map[string]any{
					"parser_version": e.cfg.ParserVersion,
				},
			},
		},
		IsSubagent:      isSub,
		ParentSessionID: parentPtr,
		Stats:           compactStats,
	}
}

func (e *Emitter) minimalSessionMeta(deg convert.SessionMeta) convert.SessionMeta {
	sid := deg.SessionID
	relPath := sanitizeUTF8(deg.NativeRelativePath)
	if err := telemetrycontract.ValidateTrajectoryRelativePath(e.cfg.Harness, relPath); err != nil || len(relPath) > 4096 {
		relPath = e.defaultDegradedRelPath(relPath)
	}
	return convert.SessionMeta{
		SessionID:          sid,
		NativeRelativePath: relPath,
		Agent: atifv18.Agent{
			Name:    CapIdentifier(e.cfg.AgentName, e.cfg.MaxIdentifierBytes),
			Version: "unknown",
		},
		Stats: map[string]any{"degraded_records": 1},
	}
}

func (e *Emitter) sanitizeSessionMetaParseError(m *convert.SessionMeta) {
	if m == nil || m.Stats == nil {
		return
	}
	pe, ok := m.Stats["parse_error"].(map[string]any)
	if !ok || pe == nil {
		return
	}
	fe, ok := pe["first_error"].(string)
	if !ok || fe == "" {
		return
	}
	sanitized := TruncateRunes(SanitizeParseError(fe, e.cfg.WorkDir), MaxParseErrorFirstErrorRunes)
	if sanitized == fe {
		return
	}
	statsCopy := make(map[string]any, len(m.Stats))
	for k, v := range m.Stats {
		statsCopy[k] = v
	}
	peCopy := make(map[string]any, len(pe))
	for k, v := range pe {
		peCopy[k] = v
	}
	peCopy["first_error"] = sanitized
	statsCopy["parse_error"] = peCopy
	m.Stats = statsCopy
}

// SanitizeParseError strips WorkDir-prefixed paths and absolute filesystem
// paths (Unix /a/b..., file:///..., Windows C:\..., UNC \\server\share...)
// from an error string before truncation so per-run scratch paths never leak
// into session_meta.stats.parse_error.first_error or break determinism across
// distinct WorkDirs.
func SanitizeParseError(msg, workDir string) string {
	if msg == "" {
		return ""
	}
	out := stripWorkDirPaths(msg, workDir)
	return stripAbsolutePaths(out)
}

func stripWorkDirPaths(msg, workDir string) string {
	wd := strings.TrimSpace(workDir)
	if wd == "" {
		return msg
	}
	rawCandidates := []string{wd}
	if cleaned := filepath.Clean(wd); cleaned != "" {
		rawCandidates = append(rawCandidates, cleaned)
	}
	if abs, err := filepath.Abs(wd); err == nil && abs != "" {
		rawCandidates = append(rawCandidates, abs)
	}
	seen := make(map[string]struct{}, len(rawCandidates)*2)
	candidates := make([]string, 0, len(rawCandidates)*2)
	addCandidate := func(c string) {
		if c == "" || c == "." || c == "/" || c == "\\" || c == string(filepath.Separator) {
			return
		}
		if _, ok := seen[c]; ok {
			return
		}
		seen[c] = struct{}{}
		candidates = append(candidates, c)
	}
	for _, c := range rawCandidates {
		addCandidate(c)
		if slashed := filepath.ToSlash(c); slashed != c {
			addCandidate(slashed)
		}
	}
	// Replace longest variants first so a shorter prefix cannot partially match.
	sort.Slice(candidates, func(i, j int) bool {
		if len(candidates[i]) != len(candidates[j]) {
			return len(candidates[i]) > len(candidates[j])
		}
		return candidates[i] < candidates[j]
	})

	var b strings.Builder
	b.Grow(len(msg))
	i := 0
	for i < len(msg) {
		// Preserve existing placeholders verbatim so repeated calls are
		// idempotent even when workDir is a substring of "<workdir>".
		if strings.HasPrefix(msg[i:], "<workdir>") {
			b.WriteString("<workdir>")
			i += len("<workdir>")
			continue
		}
		if strings.HasPrefix(msg[i:], "<path>") {
			b.WriteString("<path>")
			i += len("<path>")
			continue
		}
		if i == 0 || isPathBoundary(msg[i-1]) {
			matched := false
			for _, c := range candidates {
				if !strings.HasPrefix(msg[i:], c) {
					continue
				}
				after := i + len(c)
				last := c[len(c)-1]
				endsWithSep := last == '/' || last == '\\'
				if !endsWithSep && after < len(msg) && msg[after] != '/' && msg[after] != '\\' && isPathTokenChar(msg[after]) {
					continue
				}
				end := after
				for end < len(msg) && isPathTokenChar(msg[end]) {
					end++
				}
				b.WriteString("<workdir>")
				i = end
				matched = true
				break
			}
			if matched {
				continue
			}
		}
		b.WriteByte(msg[i])
		i++
	}
	return b.String()
}

func stripAbsolutePaths(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		atBoundary := i == 0 || isPathBoundary(s[i-1])
		if atBoundary {
			// Skip non-file URLs (e.g. https://example.com/a/b) intact;
			// strip file:///... URIs as absolute paths.
			if strings.HasPrefix(s[i:], "file:///") {
				end := i + len("file:///")
				for end < len(s) && isPathTokenChar(s[end]) {
					end++
				}
				b.WriteString("<path>")
				i = end
				continue
			}
			// Windows drive path: C:\... or C:/...
			if i+2 < len(s) && isASCIIAlpha(s[i]) && s[i+1] == ':' && (s[i+2] == '\\' || s[i+2] == '/') {
				end := i + 3
				for end < len(s) && isPathTokenChar(s[end]) {
					end++
				}
				b.WriteString("<path>")
				i = end
				continue
			}
			// Windows UNC path: \\server\share...
			if i+2 < len(s) && s[i] == '\\' && s[i+1] == '\\' && isPathTokenChar(s[i+2]) {
				end := i + 2
				for end < len(s) && isPathTokenChar(s[end]) {
					end++
				}
				if strings.IndexByte(s[i+2:end], '\\') >= 0 {
					b.WriteString("<path>")
					i = end
					continue
				}
			}
			// Unix absolute path with at least two segments: /seg1/seg2...
			if s[i] == '/' && i+1 < len(s) && isPathTokenChar(s[i+1]) && s[i+1] != '/' {
				end := i + 1
				for end < len(s) && isPathTokenChar(s[end]) {
					end++
				}
				if strings.IndexByte(s[i+1:end], '/') >= 0 {
					b.WriteString("<path>")
					i = end
					continue
				}
			}
		} else if s[i] == ':' && i+2 < len(s) && s[i+1] == '/' && s[i+2] == '/' {
			// URL scheme delimiter (e.g. https://...): copy the rest of the
			// URL token verbatim so its path portion is not mistaken for a
			// Unix filesystem path.
			end := i + 3
			for end < len(s) && isPathTokenChar(s[end]) {
				end++
			}
			b.WriteString(s[i:end])
			i = end
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isPathBoundary(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', '"', '\'', '`', '(', '[', '{', '=', ':', ',', ';', '<', '>':
		return true
	default:
		return false
	}
}

func isPathTokenChar(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', '"', '\'', '`', '(', ')', '[', ']', '{', '}', ',', ';', ':', '<', '>':
		return false
	default:
		return true
	}
}
