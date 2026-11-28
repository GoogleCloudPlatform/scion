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
	"strings"
	"time"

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

		enforceStepEnvelopeBudget(rec.SessionID, rec.ATIFStep, telemetrycontract.MaxNormalizerLineBytes)
		line, err := convert.MarshalRecord(rec)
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
			degraded := degradeUsageRecord(*rec.Usage, st.run)
			rec.Usage = &degraded
			st.recordDegraded(degraded.SessionID)
		}
		return emit(rec)

	case convert.RecordTypeSessionMeta:
		if rec.SessionMeta == nil {
			return nil
		}
		line, err := convert.MarshalRecord(rec)
		if err != nil || convert.ValidateRecordLine(convert.RecordTypeSessionMeta, line, HarnessName, 0) != nil {
			degraded := degradeSessionMeta(*rec.SessionMeta)
			rec.SessionMeta = &degraded
		}
		return emit(rec)

	default:
		return emit(rec)
	}
}

// enforceStepEnvelopeBudget guarantees that the full JSONL atif_step envelope
// (`{"type":"atif_step","session_id":"...","step":...}`) fits within maxBytes
// while preserving step.Metrics and step.Metrics.Extra intact.
func enforceStepEnvelopeBudget(sessionID string, step *atifv18.Step, maxBytes int) {
	encodedLen := func() int {
		b, err := convert.MarshalRecord(convert.Record{
			Type:      convert.RecordTypeATIFStep,
			SessionID: sessionID,
			ATIFStep:  step,
		})
		if err != nil {
			return maxBytes + 1
		}
		return len(b)
	}
	if encodedLen() <= maxBytes {
		return
	}

	markTruncated := func() {
		step.Extra = ensureExtraMap(step.Extra)
		step.Extra["truncated"] = true
	}

	// Stage 1: iteratively halve the largest text/observation/args offender.
	for iter := 0; iter < 64 && encodedLen() > maxBytes; iter++ {
		bestKind := ""
		bestIdx := -1
		bestEncLen := 0

		if step.Observation != nil {
			for i := range step.Observation.Results {
				c := step.Observation.Results[i].Content
				if c != nil && !c.IsParts && len(c.Text) > len(truncationMarker)+16 {
					if eb, err := json.Marshal(c.Text); err == nil && len(eb) > bestEncLen {
						bestEncLen = len(eb)
						bestKind = "obs"
						bestIdx = i
					}
				}
			}
		}
		if !step.Message.IsParts && len(step.Message.Text) > len(truncationMarker)+16 {
			if eb, err := json.Marshal(step.Message.Text); err == nil && len(eb) > bestEncLen {
				bestEncLen = len(eb)
				bestKind = "msg"
			}
		}
		if step.ReasoningContent != nil && len(*step.ReasoningContent) > len(truncationMarker)+16 {
			if eb, err := json.Marshal(*step.ReasoningContent); err == nil && len(eb) > bestEncLen {
				bestEncLen = len(eb)
				bestKind = "reason"
			}
		}
		for i := range step.ToolCalls {
			if _, already := step.ToolCalls[i].Arguments["_truncated"]; already {
				continue
			}
			if eb, err := json.Marshal(step.ToolCalls[i].Arguments); err == nil && len(eb) > 256 && len(eb) > bestEncLen {
				bestEncLen = len(eb)
				bestKind = "args"
				bestIdx = i
			}
		}

		if bestKind == "" {
			break
		}
		switch bestKind {
		case "obs":
			c := step.Observation.Results[bestIdx].Content
			newCap := len(c.Text) / 2
			if newCap < len(truncationMarker)+16 {
				newCap = len(truncationMarker) + 16
			}
			trimmed, _ := truncateText(c.Text, newCap)
			mc := atifv18.TextMessage(trimmed)
			step.Observation.Results[bestIdx].Content = &mc
			step.Observation.Results[bestIdx].Extra = ensureExtraMap(step.Observation.Results[bestIdx].Extra)
			step.Observation.Results[bestIdx].Extra["truncated"] = true
			markTruncated()
		case "msg":
			newCap := len(step.Message.Text) / 2
			if newCap < len(truncationMarker)+16 {
				newCap = len(truncationMarker) + 16
			}
			trimmed, _ := truncateText(step.Message.Text, newCap)
			step.Message = atifv18.TextMessage(trimmed)
			markTruncated()
		case "reason":
			newCap := len(*step.ReasoningContent) / 2
			if newCap < len(truncationMarker)+16 {
				newCap = len(truncationMarker) + 16
			}
			trimmed, _ := truncateText(*step.ReasoningContent, newCap)
			step.ReasoningContent = &trimmed
			markTruncated()
		case "args":
			ab, _ := json.Marshal(step.ToolCalls[bestIdx].Arguments)
			step.ToolCalls[bestIdx].Arguments = map[string]any{
				"_truncated":      true,
				"_original_bytes": len(ab),
			}
			markTruncated()
		}
	}

	// Stage 2: drop excess tool calls (and matching observations) from the tail
	// if count-driven overhead still exceeds the full envelope budget.
	if encodedLen() > maxBytes && len(step.ToolCalls) > 0 {
		droppedTotal := 0
		if step.Extra != nil {
			if existing, ok := step.Extra["truncated_tool_calls"].(int); ok {
				droppedTotal = existing
			}
		}
		for len(step.ToolCalls) > 0 && encodedLen() > maxBytes {
			keep := len(step.ToolCalls) / 2
			droppedTotal += len(step.ToolCalls) - keep
			step.ToolCalls = step.ToolCalls[:keep]
			filterObservationsToToolCalls(step)
			markTruncated()
			step.Extra["truncated_tool_calls"] = droppedTotal
		}
	}

	// Stage 3: replace bulky content and non-essential extras with compact
	// markers while preserving step.Metrics and step.Metrics.Extra intact.
	if encodedLen() > maxBytes {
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
	}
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
				if v, ok := scionRaw[k].(int64); ok && v >= 0 {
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

func degradeUsageRecord(orig telemetrycontract.UsageRecordInput, run *runSharedState) telemetrycontract.UsageRecordInput {
	out := telemetrycontract.UsageRecordInput{
		SessionID:          capIdentifier(orig.SessionID, maxIdentifierBytes*2+16),
		NativeRequestIDRaw: shapeGateRequestID(orig.NativeRequestIDRaw),
		DedupeKey:          orig.DedupeKey,
		EventTS:            normalizeTimestampStrict(orig.EventTS),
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
	if out.EventTS == "" {
		out.EventTS = time.Unix(0, 0).UTC().Format(time.RFC3339)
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
	return out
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
