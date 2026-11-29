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

package claude

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
)

const (
	// maxIdentifierBytes bounds free-form identifier strings ingested from
	// transcripts (model, message.id, requestId, sessionId, agentId, uuid,
	// tool names, tool call IDs, version, speed, service_tier, stop_reason,
	// stop_sequence, media_type). Even under worst-case 6x JSON escaping,
	// 256 bytes encodes to <= 1.5 KiB.
	maxIdentifierBytes = 256

	// maxCWDBytes bounds extra.cwd at ingestion (<= 6 KiB worst-case escaped).
	maxCWDBytes = 1024

	// maxToolCallsPerTurn caps how many tool calls are retained on a single
	// ATIF step before excess calls are counted in extra.truncated_tool_calls.
	maxToolCallsPerTurn = 128

	degradedStepMarker = "[degraded: record exceeded size or validation limits]"
)

// capIdentifier normalizes an ingested identifier string. If s exceeds
// maxBytes, it is replaced with a deterministic hash stand-in
// ("h:<32-hex-chars>") so uniqueness and determinism survive while bounding
// encoded line size.
func capIdentifier(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return "h:" + sha256Hex16(s)
}

func sha256Hex16(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:16])
}

// escapeDedupePart escapes '%' and ':' so dedupe_key components are injective
// and no raw identifier containing ":iter:" or ":" can collide across fields.
func escapeDedupePart(s string) string {
	if !strings.ContainsAny(s, "%:") {
		return s
	}
	var sb strings.Builder
	sb.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '%':
			sb.WriteString("%25")
		case ':':
			sb.WriteString("%3A")
		default:
			sb.WriteByte(s[i])
		}
	}
	return sb.String()
}

// jsonEncodedByteCost returns the exact number of bytes Go's encoding/json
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

// jsonEncodedStringLen computes the exact byte length of json.Marshal(s)
// (including surrounding quotes) in O(len(s)) time with zero allocations.
func jsonEncodedStringLen(s string) int {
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

// truncateToEncodedBudget truncates s on a UTF-8 rune boundary so that
// jsonEncodedStringLen(result) <= maxEncodedBytes, appending truncationMarker
// when truncated. Runs in O(len(s)) time with at most one string allocation.
func truncateToEncodedBudget(s string, maxEncodedBytes int) (string, bool) {
	if jsonEncodedStringLen(s) <= maxEncodedBytes {
		return s, false
	}
	markerEnc := jsonEncodedStringLen(truncationMarker) - 2 // without quotes
	budget := maxEncodedBytes - 2 - markerEnc               // inner bytes before marker
	if budget <= 0 {
		return truncationMarker, true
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
	return s[:cut] + truncationMarker, true
}

// approxJSONValueEncodedLen computes a deterministic upper-bound estimate of
// the JSON-encoded byte length of an arbitrary decoded JSON value without
// marshalling the whole structure. Map keys are visited in sorted order and
// every return value is clamped to limit+1 so the result is completely
// independent of Go's randomized map iteration order.
func approxJSONValueEncodedLen(v any, limit int) int {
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
		return clamp(jsonEncodedStringLen(x))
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
			n += approxJSONValueEncodedLen(item, limit-n) + 1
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
			n += jsonEncodedStringLen(k) + 2
			if n > limit {
				return limit + 1
			}
			n += approxJSONValueEncodedLen(x[k], limit-n)
		}
		return clamp(n)
	default:
		return clamp(32)
	}
}

// emitRecord is the single emit choke point for every usage_record, atif_step,
// and session_meta leaving the Claude converter. It guarantees:
//   - the full encoded JSONL envelope is <= telemetrycontract.MaxNormalizerLineBytes;
//   - the encoded line passes its matching L1 validator (and ATIF-v1.8 JSON
//     Schema + step semantics for atif_step);
//   - oversized or invalid records degrade to a valid marker form preserving
//     token metrics and are counted in session stats (degraded_records) rather
//     than aborting the run or dropping silently.
func (st *fileState) emitRecord(rec convert.Record, emit func(convert.Record) error) error {
	switch rec.Type {
	case convert.RecordTypeATIFStep:
		if rec.ATIFStep == nil {
			return nil
		}
		if rec.SessionID == "" {
			rec.SessionID = st.sessionID
		}
		rec.SessionID = capIdentifier(rec.SessionID, maxIdentifierBytes*2+16)
		prevStepID := st.run.lastValidatedStepID[rec.SessionID]

		line, err := enforceStepEnvelopeBudget(rec.SessionID, rec.ATIFStep, telemetrycontract.MaxNormalizerLineBytes)
		if err != nil || convert.ValidateRecordLine(convert.RecordTypeATIFStep, line, HarnessName, prevStepID) != nil {
			rec.ATIFStep = degradeATIFStep(rec.ATIFStep, prevStepID)
			st.recordDegraded(rec.SessionID)
			line, err = convert.MarshalRecord(rec)
			if err != nil || convert.ValidateRecordLine(convert.RecordTypeATIFStep, line, HarnessName, prevStepID) != nil {
				// Absolute minimal fallback without metrics if metrics themselves
				// could not be validated.
				rec.ATIFStep = minimalATIFStep(rec.ATIFStep.StepID, prevStepID, rec.ATIFStep.Source)
			}
		}
		st.run.lastValidatedStepID[rec.SessionID] = rec.ATIFStep.StepID
		return emit(rec)

	case convert.RecordTypeUsage:
		if rec.Usage == nil {
			return nil
		}
		line, err := convert.MarshalRecord(rec)
		if err != nil || convert.ValidateRecordLine(convert.RecordTypeUsage, line, HarnessName, 0) != nil {
			degraded, ok := degradeUsageRecord(*rec.Usage, st.run)
			if !ok {
				st.recordParseError("dropped usage_record without valid timestamp during degradation")
				st.recordDegraded(rec.Usage.SessionID)
				return nil
			}
			rec.Usage = &degraded
			st.recordDegraded(degraded.SessionID)
		}
		return emit(rec)

	case convert.RecordTypeSessionMeta:
		return emitSessionMetaRecord(rec, emit)

	default:
		return emit(rec)
	}
}

func emitSessionMetaRecord(rec convert.Record, emit func(convert.Record) error) error {
	if rec.SessionMeta == nil {
		return nil
	}
	line, err := convert.MarshalRecord(rec)
	if err != nil || convert.ValidateRecordLine(convert.RecordTypeSessionMeta, line, HarnessName, 0) != nil {
		degraded := degradeSessionMeta(*rec.SessionMeta)
		rec.SessionMeta = &degraded
	}
	return emit(rec)
}

// enforceStepEnvelopeBudget guarantees that the full JSONL atif_step envelope
// (`{"type":"atif_step","session_id":"...","step":...}`) fits within maxBytes
// while preserving step.Metrics and step.Metrics.Extra intact, returning the
// final encoded envelope bytes.
//
// Shrinking is O(fields) using zero-allocation encoded-byte accounting and
// single-pass water-filling truncation, performing only one confirming
// full-envelope marshal rather than re-marshalling per iteration.
func enforceStepEnvelopeBudget(sessionID string, step *atifv18.Step, maxBytes int) ([]byte, error) {
	marshalEnvelope := func() ([]byte, error) {
		return convert.MarshalRecord(convert.Record{
			Type:      convert.RecordTypeATIFStep,
			SessionID: sessionID,
			ATIFStep:  step,
		})
	}

	// Compute encoded sizes of all variable fields in O(fields) without
	// allocating or marshalling the full envelope.
	fixedEst := 512 + jsonEncodedStringLen(sessionID)
	if step.ModelName != nil {
		fixedEst += jsonEncodedStringLen(*step.ModelName)
	}
	if step.Extra != nil {
		fixedEst += approxJSONValueEncodedLen(step.Extra, maxBytes)
	}
	if step.Metrics != nil {
		fixedEst += 512
		if step.Metrics.Extra != nil {
			fixedEst += approxJSONValueEncodedLen(step.Metrics.Extra, maxBytes)
		}
	}

	msgLen := 0
	if !step.Message.IsParts {
		msgLen = jsonEncodedStringLen(step.Message.Text)
	}
	reasonLen := 0
	if step.ReasoningContent != nil {
		reasonLen = jsonEncodedStringLen(*step.ReasoningContent)
	}

	argLens := make([]int, len(step.ToolCalls))
	toolHeaderSum := 0
	argSum := 0
	for i := range step.ToolCalls {
		tc := &step.ToolCalls[i]
		toolHeaderSum += 64 + jsonEncodedStringLen(tc.ToolCallID) + jsonEncodedStringLen(tc.FunctionName)
		al := approxJSONValueEncodedLen(tc.Arguments, maxBytes)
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
				obsHeaderSum += jsonEncodedStringLen(*res.SourceCallID)
			}
			if res.Content != nil && !res.Content.IsParts {
				ol := jsonEncodedStringLen(res.Content.Text)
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
		step.Extra = ensureExtraMap(step.Extra)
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
		minFieldEnc := len(truncationMarker) + 32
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
					trimmed, _ := truncateToEncodedBudget(step.Message.Text, capPerField)
					newLen := jsonEncodedStringLen(trimmed)
					step.Message = atifv18.TextMessage(trimmed)
					runningTotal -= ref.size - newLen
					markTruncated()
				case "reason":
					trimmed, _ := truncateToEncodedBudget(*step.ReasoningContent, capPerField)
					newLen := jsonEncodedStringLen(trimmed)
					step.ReasoningContent = &trimmed
					runningTotal -= ref.size - newLen
					markTruncated()
				case "obs":
					c := step.Observation.Results[ref.idx].Content
					trimmed, _ := truncateToEncodedBudget(c.Text, capPerField)
					newLen := jsonEncodedStringLen(trimmed)
					mc := atifv18.TextMessage(trimmed)
					step.Observation.Results[ref.idx].Content = &mc
					step.Observation.Results[ref.idx].Extra = ensureExtraMap(step.Observation.Results[ref.idx].Extra)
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
			runningTotal -= 64 + jsonEncodedStringLen(tc.ToolCallID) + jsonEncodedStringLen(tc.FunctionName) + argLens[idx]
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
	const fallbackMarker = "[truncated: line exceeded 1 MiB limit]"
	step.Message = atifv18.TextMessage(fallbackMarker)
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
		step.Extra = ensureExtraMap(step.Extra)
		step.Extra["truncated_tool_calls"] = droppedTotal
	} else {
		step.Observation = nil
	}
	if step.ModelName != nil {
		m := capIdentifier(*step.ModelName, maxIdentifierBytes)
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

func degradeATIFStep(orig *atifv18.Step, prevStepID int) *atifv18.Step {
	stepID := orig.StepID
	if stepID <= prevStepID {
		stepID = prevStepID + 1
	}
	src := normalizeStepSource(orig.Source)
	extra := map[string]any{"degraded": true}
	if src == "user" {
		extra["scion"] = map[string]any{"scion_input_channel": "unknown"}
	}
	out := &atifv18.Step{
		StepID:  stepID,
		Source:  src,
		Message: atifv18.TextMessage(degradedStepMarker),
		Extra:   extra,
	}
	if orig.Timestamp != nil {
		if ts := normalizeTimestampStrict(*orig.Timestamp); ts != "" {
			out.Timestamp = &ts
		}
	}
	if src == "agent" {
		if orig.ModelName != nil && *orig.ModelName != "" {
			m := capIdentifier(*orig.ModelName, maxIdentifierBytes)
			out.ModelName = &m
		}
		if orig.Metrics != nil {
			out.Metrics = sanitizeATIFMetrics(orig.Metrics)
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
		Message: atifv18.TextMessage(degradedStepMarker),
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

func sanitizeATIFMetrics(orig *atifv18.Metrics) *atifv18.Metrics {
	if orig == nil {
		return nil
	}
	m := &atifv18.Metrics{
		PromptTokens:     nonNegPtr(orig.PromptTokens),
		CompletionTokens: nonNegPtr(orig.CompletionTokens),
		CachedTokens:     nonNegPtr(orig.CachedTokens),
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
					scion[k] = capIdentifier(v, maxIdentifierBytes)
				}
			}
			if len(scion) > 0 {
				m.Extra = map[string]any{"scion": scion}
			}
		}
	}
	return m
}

func degradeUsageRecord(orig telemetrycontract.UsageRecordInput, run *runSharedState) (telemetrycontract.UsageRecordInput, bool) {
	eventTS := normalizeTimestampStrict(orig.EventTS)
	if eventTS == "" {
		// Never fabricate a synthetic timestamp on usage_record.
		return telemetrycontract.UsageRecordInput{}, false
	}
	out := telemetrycontract.UsageRecordInput{
		SessionID:          capIdentifier(orig.SessionID, maxIdentifierBytes*2+16),
		NativeRequestIDRaw: shapeGateRequestID(orig.NativeRequestIDRaw),
		DedupeKey:          orig.DedupeKey,
		EventTS:            eventTS,
		Model:              capIdentifier(orig.Model, maxIdentifierBytes),
		ModelSource:        orig.ModelSource,
		ServiceTier:        capIdentifier(orig.ServiceTier, maxIdentifierBytes),
		Status:             orig.Status,
		Calls:              orig.Calls,
		Input:              nonNegPtr(orig.Input),
		Output:             nonNegPtr(orig.Output),
		CacheRead:          nonNegPtr(orig.CacheRead),
		CacheWrite:         nonNegPtr(orig.CacheWrite),
		CacheWrite1h:       nonNegPtr(orig.CacheWrite1h),
		Reasoning:          nonNegPtr(orig.Reasoning),
		InputDerivation:    orig.InputDerivation,
		TokenStatus:        orig.TokenStatus,
		ReportedCostMicros: nonNegPtr(orig.ReportedCostMicros),
		IsSubagent:         orig.IsSubagent,
		SubagentID:         capIdentifier(orig.SubagentID, maxIdentifierBytes),
	}
	if out.ReportedCostMicros != nil {
		out.ReportedCostCurrency = capIdentifier(orig.ReportedCostCurrency, 32)
		out.ReportedCostSource = capIdentifier(orig.ReportedCostSource, 64)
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
	sumIR := ptrVal(out.Input) + ptrVal(out.CacheRead)
	if out.CacheWrite != nil && sumIR > math.MaxInt64-*out.CacheWrite {
		out.CacheWrite = nil
	}
	if !strings.HasPrefix(out.DedupeKey, HarnessName+":") || len(out.DedupeKey) <= len(HarnessName)+1 || len(out.DedupeKey) > maxIdentifierBytes*3 {
		candidate := HarnessName + ":h:" + sha256Hex16(orig.DedupeKey)
		if run != nil {
			for seq := 0; ; seq++ {
				k := candidate
				if seq > 0 {
					k = fmt.Sprintf("%s:%d", candidate, seq)
				}
				kh := hashKey16(k)
				if _, seen := run.emittedDedupeKeys[kh]; !seen {
					run.emittedDedupeKeys[kh] = struct{}{}
					candidate = k
					break
				}
			}
		}
		out.DedupeKey = candidate
	}
	return out, true
}

func degradeSessionMeta(orig convert.SessionMeta) convert.SessionMeta {
	sid := capIdentifier(orig.SessionID, maxIdentifierBytes*2+16)
	if sid == "" {
		sid = "unknown"
	}
	relPath := orig.NativeRelativePath
	if err := telemetrycontract.ValidateTrajectoryRelativePath(HarnessName, relPath); err != nil || len(relPath) > 4096 {
		relPath = fmt.Sprintf(".claude/projects/-degraded/h-%s.jsonl", sha256Hex16(orig.NativeRelativePath))
	}
	ver := capIdentifier(orig.Agent.Version, maxIdentifierBytes)
	if ver == "" {
		ver = "unknown"
	}
	var modelPtr *string
	if orig.Agent.ModelName != nil && *orig.Agent.ModelName != "" {
		m := capIdentifier(*orig.Agent.ModelName, maxIdentifierBytes)
		modelPtr = &m
	}
	var parentPtr *string
	isSub := orig.IsSubagent
	if isSub {
		p := ""
		if orig.ParentSessionID != nil {
			p = capIdentifier(*orig.ParentSessionID, maxIdentifierBytes)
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
	for _, k := range []string{
		"lines_read", "steps_emitted", "usage_records_emitted",
		"partial_trailing_lines", "skipped_sidechain", "dropped_synthetic",
		"compaction_events", "api_error_events", "duplicate_usage_skipped",
	} {
		if orig.Stats != nil {
			if v, ok := orig.Stats[k]; ok {
				compactStats[k] = v
			}
		}
	}
	if orig.Stats != nil {
		if pe, ok := orig.Stats["parse_error"].(map[string]any); ok {
			cnt, _ := pe["count"].(int)
			fe, _ := pe["first_error"].(string)
			compactStats["parse_error"] = map[string]any{
				"count":       cnt,
				"first_error": truncateRunes(fe, 256),
			}
		}
	}

	return convert.SessionMeta{
		SessionID:          sid,
		NativeRelativePath: relPath,
		Agent: atifv18.Agent{
			Name:      "claude-code",
			Version:   ver,
			ModelName: modelPtr,
			Extra: map[string]any{
				"scion": map[string]any{
					"parser_version": ParserVersion,
				},
			},
		},
		IsSubagent:      isSub,
		ParentSessionID: parentPtr,
		Stats:           compactStats,
	}
}
