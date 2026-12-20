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

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv2 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v2"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
)

type v2StepTrackKey struct {
	sessionID    string
	trajectoryID string
}

// EmitterV2 is the single emit choke point for an ATIF-v2.0 converter run
// (interface_version 2). It shares DedupeGuard, SessionTracker, path
// sanitization, and Tier A usage_record emission with Emitter so Tier A logic
// is never duplicated.
type EmitterV2 struct {
	base                *Emitter
	lastValidatedStepID map[v2StepTrackKey]int
	emittedMeta         map[string]bool
}

// NewEmitterV2 validates cfg and returns an EmitterV2 wrapping emit.
func NewEmitterV2(cfg Config, emit func(convert.Record) error) (*EmitterV2, error) {
	base, err := NewEmitter(cfg, emit)
	if err != nil {
		return nil, err
	}
	return &EmitterV2{
		base:                base,
		lastValidatedStepID: make(map[v2StepTrackKey]int),
		emittedMeta:         make(map[string]bool),
	}, nil
}

// Dedupe returns the EmitterV2's run-wide DedupeGuard.
func (e *EmitterV2) Dedupe() *DedupeGuard { return e.base.Dedupe() }

// Sessions returns the EmitterV2's run-wide SessionTracker.
func (e *EmitterV2) Sessions() *SessionTracker { return e.base.Sessions() }

// EmitUsage routes a Tier A usage_record through the shared Emitter so
// deduplication, validation, and degradation stay identical across v1.8 and v2.0.
func (e *EmitterV2) EmitUsage(rec telemetrycontract.UsageRecordInput) error {
	return e.base.EmitUsage(rec)
}

// EmitStepV2 validates, budgets (<= MaxLineBytes), and emits an ATIF-v2.0
// atif_v2_step record. Sequential 1-based step_id is enforced per
// (session_id, trajectory_id), and oversized steps undergo progressive v2
// truncation recording modified_fields before falling back to a minimal valid
// degraded step that preserves metrics.
func (e *EmitterV2) EmitStepV2(sessionID, trajectoryID string, step *atifv2.Step) error {
	if step == nil {
		return nil
	}
	normSID, err := e.base.resolveEmittedSID(sessionID, convert.RecordTypeATIFV2Step)
	if err != nil {
		return err
	}
	if sess := e.base.sessions.getNormalized(normSID); sess != nil && sess.IndexOnly {
		sess.SuppressedSteps++
		return nil
	}
	if trajectoryID == "" {
		trajectoryID = normSID
	} else {
		trajectoryID = CapIdentifier(trajectoryID, e.base.cfg.MaxSessionIDBytes)
	}

	trackKey := v2StepTrackKey{sessionID: normSID, trajectoryID: trajectoryID}
	prevStepID := e.lastValidatedStepID[trackKey]
	expectedStepID := prevStepID + 1
	if expectedStepID > math.MaxInt32 {
		e.base.recordParseError(normSID, "dropped atif_v2_step: step_id exceeded int32 maximum")
		e.base.recordDegraded(normSID)
		return nil
	}

	stepCopy := cloneStepV2Shallow(step)
	degraded := false
	if stepCopy.StepID != expectedStepID {
		stepCopy.StepID = expectedStepID
		degraded = true
	}

	rec := convert.Record{
		Type:         convert.RecordTypeATIFV2Step,
		SessionID:    normSID,
		TrajectoryID: trajectoryID,
		ATIFV2Step:   stepCopy,
	}

	line, err := EnforceStepV2EnvelopeBudget(normSID, trajectoryID, rec.ATIFV2Step, e.base.cfg.MaxLineBytes, e.base.cfg.MaxIdentifierBytes)
	if err != nil || len(line) > e.base.cfg.MaxLineBytes || convert.ValidateRecordLineV2(convert.RecordTypeATIFV2Step, line, e.base.cfg.Harness, prevStepID) != nil {
		rec.ATIFV2Step = degradeATIFV2Step(rec.ATIFV2Step, prevStepID, e.base.cfg.MaxIdentifierBytes)
		degraded = true
		line, err = convert.MarshalRecord(rec)
		if err != nil || len(line) > e.base.cfg.MaxLineBytes || convert.ValidateRecordLineV2(convert.RecordTypeATIFV2Step, line, e.base.cfg.Harness, prevStepID) != nil {
			rec.ATIFV2Step = minimalATIFV2Step(expectedStepID, prevStepID, rec.ATIFV2Step.Source, rec.ATIFV2Step.Metrics, e.base.cfg.MaxIdentifierBytes)
			line, err = convert.MarshalRecord(rec)
			if err != nil || len(line) > e.base.cfg.MaxLineBytes || convert.ValidateRecordLineV2(convert.RecordTypeATIFV2Step, line, e.base.cfg.Harness, prevStepID) != nil {
				// Last-resort minimal step without metrics if metrics themselves caused failure.
				rec.ATIFV2Step = minimalATIFV2Step(expectedStepID, prevStepID, rec.ATIFV2Step.Source, nil, e.base.cfg.MaxIdentifierBytes)
				line, err = convert.MarshalRecord(rec)
				if err != nil || len(line) > e.base.cfg.MaxLineBytes || convert.ValidateRecordLineV2(convert.RecordTypeATIFV2Step, line, e.base.cfg.Harness, prevStepID) != nil {
					e.base.recordParseError(normSID, "dropped atif_v2_step: minimal fallback failed validation")
					e.base.recordDegraded(normSID)
					return nil
				}
			}
		}
	}
	if degraded {
		e.base.recordDegraded(normSID)
	}
	e.lastValidatedStepID[trackKey] = rec.ATIFV2Step.StepID
	return e.base.emit(rec)
}

// EmitSessionMetaV2 validates, sanitizes, and emits a v2.0 session_meta record.
func (e *EmitterV2) EmitSessionMetaV2(meta *convert.SessionMetaV2) error {
	if meta == nil {
		return nil
	}
	m := *meta
	normSID := e.base.resolveMetaSID(m.SessionID)
	m.SessionID = normSID
	if m.TrajectoryID == "" {
		m.TrajectoryID = normSID
	}
	if e.emittedMeta[normSID] {
		return fmt.Errorf("kit.EmitterV2: duplicate session_meta for session %q (call EmitAllSessionMetaV2 once at end of run)", normSID)
	}
	e.sanitizeSessionMetaV2ParseError(&m)
	rec := convert.Record{
		Type:          convert.RecordTypeSessionMeta,
		SessionMetaV2: &m,
	}
	line, err := convert.MarshalRecord(rec)
	if err != nil || len(line) > e.base.cfg.MaxLineBytes || convert.ValidateRecordLineV2(convert.RecordTypeSessionMeta, line, e.base.cfg.Harness, 0) != nil {
		degraded := e.degradeSessionMetaV2(m)
		rec.SessionMetaV2 = &degraded
		line, err = convert.MarshalRecord(rec)
		if err != nil || len(line) > e.base.cfg.MaxLineBytes || convert.ValidateRecordLineV2(convert.RecordTypeSessionMeta, line, e.base.cfg.Harness, 0) != nil {
			minimal := e.minimalSessionMetaV2(degraded)
			rec.SessionMetaV2 = &minimal
			line, err = convert.MarshalRecord(rec)
			var failErr error
			if err != nil {
				failErr = err
			} else if len(line) > e.base.cfg.MaxLineBytes {
				failErr = fmt.Errorf("encoded line %d bytes exceeds max %d", len(line), e.base.cfg.MaxLineBytes)
			} else if vErr := convert.ValidateRecordLineV2(convert.RecordTypeSessionMeta, line, e.base.cfg.Harness, 0); vErr != nil {
				failErr = vErr
			}
			if failErr != nil {
				return fmt.Errorf("kit.EmitterV2: session_meta %q failed validation even after minimal fallback: %w", normSID, failErr)
			}
		}
	}
	e.emittedMeta[rec.SessionMetaV2.SessionID] = true
	return e.base.emit(rec)
}

// EmitAllSessionMetaV2 emits exactly one aggregated v2.0 session_meta per
// session in the SessionTracker in deterministic first-seen order.
func (e *EmitterV2) EmitAllSessionMetaV2(fallbackAgentVersion string, defaultZeroStatKeys []string) error {
	for _, sess := range e.base.sessions.Sessions() {
		s := sess
		if sess.ParseErrors > 0 && sess.FirstParseError != "" {
			sessCopy := *sess
			sessCopy.FirstParseError = SanitizeParseError(sess.FirstParseError, e.base.cfg.WorkDir)
			s = &sessCopy
		}
		meta := BuildSessionMetaV2(s, e.base.cfg.AgentName, e.base.cfg.ParserVersion, fallbackAgentVersion, defaultZeroStatKeys)
		if err := e.EmitSessionMetaV2(meta); err != nil {
			return err
		}
	}
	return nil
}

// BuildSessionMetaV2 constructs the canonical v2.0 convert.SessionMetaV2 for
// sess, populating stats identically to BuildSessionMeta while mapping agent
// metadata to atifv2.AgentMetadata.
func BuildSessionMetaV2(
	sess *Session,
	agentName string,
	parserVersion string,
	fallbackAgentVersion string,
	defaultZeroStatKeys []string,
) *convert.SessionMetaV2 {
	v1 := BuildSessionMeta(sess, agentName, parserVersion, fallbackAgentVersion, defaultZeroStatKeys)
	ver := v1.Agent.Version
	agent := atifv2.AgentMetadata{
		Name:    v1.Agent.Name,
		Version: &ver,
	}
	if v1.Agent.ModelName != nil && *v1.Agent.ModelName != "" {
		mn := *v1.Agent.ModelName
		agent.Model = &atifv2.ModelMetadata{Name: &mn}
	}
	return &convert.SessionMetaV2{
		SessionID:          v1.SessionID,
		TrajectoryID:       v1.SessionID,
		NativeRelativePath: v1.NativeRelativePath,
		Agent:              agent,
		IsSubagent:         v1.IsSubagent,
		ParentSessionID:    v1.ParentSessionID,
		Stats:              v1.Stats,
	}
}

func cloneStepV2Shallow(s *atifv2.Step) *atifv2.Step {
	cp := *s
	if len(s.Content) > 0 {
		cp.Content = make([]atifv2.ContentPart, len(s.Content))
		copy(cp.Content, s.Content)
	}
	if len(s.Actions) > 0 {
		cp.Actions = make([]atifv2.Action, len(s.Actions))
		copy(cp.Actions, s.Actions)
		for i := range cp.Actions {
			if len(cp.Actions[i].Output) > 0 {
				out := make([]atifv2.OutputContentPart, len(cp.Actions[i].Output))
				copy(out, cp.Actions[i].Output)
				cp.Actions[i].Output = out
			}
		}
	}
	return &cp
}

func recordFieldTruncation(mf map[string]atifv2.FieldModification, field string, origBytes int64, strategy string) map[string]atifv2.FieldModification {
	if mf == nil {
		mf = make(map[string]atifv2.FieldModification)
	}
	if origBytes < 0 {
		origBytes = 0
	}
	ob := origBytes
	ti := &atifv2.TruncationInfo{
		OriginalBytes: &ob,
	}
	if strategy != "" {
		st := strategy
		ti.Strategy = &st
	}
	mod := mf[field]
	mod.Truncation = ti
	mf[field] = mod
	return mf
}

// EnforceStepV2EnvelopeBudget guarantees that the full JSONL atif_v2_step
// envelope (`{"type":"atif_v2_step","session_id":"...","trajectory_id":"...","step":...}`)
// fits within maxBytes while preserving step.Metrics intact. Oversized fields
// undergo progressive ATIF v2.0 truncation recording modified_fields
// (`truncation: { original_bytes, strategy }`).
func EnforceStepV2EnvelopeBudget(sessionID, trajectoryID string, step *atifv2.Step, maxBytes, maxIdentifierBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = telemetrycontract.MaxNormalizerLineBytes
	}
	if maxIdentifierBytes <= 0 {
		maxIdentifierBytes = DefaultMaxIdentifierBytes
	}
	marshalEnvelope := func() ([]byte, error) {
		return convert.MarshalRecord(convert.Record{
			Type:         convert.RecordTypeATIFV2Step,
			SessionID:    sessionID,
			TrajectoryID: trajectoryID,
			ATIFV2Step:   step,
		})
	}

	// Compute O(fields) conservative estimate without marshalling.
	fixedEst := 512 + JSONEncodedStringLen(sessionID) + JSONEncodedStringLen(trajectoryID)
	if step.Model != nil && step.Model.Name != nil {
		fixedEst += JSONEncodedStringLen(*step.Model.Name) + 64
	}
	if step.Extensions != nil {
		fixedEst += ApproxJSONValueEncodedLen(step.Extensions, maxBytes)
	}
	if step.Metrics != nil {
		fixedEst += 512
	}

	type textSlot struct {
		kind      string // "content_text", "content_reasoning", "action_output"
		partIdx   int
		actionIdx int
		outIdx    int
		size      int
	}
	var slots []textSlot
	textSum := 0
	contentOverhead := 0
	for i := range step.Content {
		p := &step.Content[i]
		contentOverhead += 64
		if p.Text != nil {
			sz := JSONEncodedStringLen(*p.Text)
			slots = append(slots, textSlot{kind: "content_text", partIdx: i, size: sz})
			textSum += sz
		}
		if p.Reasoning != nil && p.Reasoning.Text != nil {
			sz := JSONEncodedStringLen(*p.Reasoning.Text)
			slots = append(slots, textSlot{kind: "content_reasoning", partIdx: i, size: sz})
			textSum += sz
		}
		if p.Data != nil {
			contentOverhead += ApproxJSONValueEncodedLen(p.Data, maxBytes)
		}
	}

	argLens := make([]int, len(step.Actions))
	actionHeaderSum := 0
	argSum := 0
	for i := range step.Actions {
		a := &step.Actions[i]
		actionHeaderSum += 128 + JSONEncodedStringLen(a.ActionID) + JSONEncodedStringLen(a.Name)
		al := ApproxJSONValueEncodedLen(a.Arguments, maxBytes)
		argLens[i] = al
		argSum += al
		for j := range a.Output {
			op := &a.Output[j]
			actionHeaderSum += 64
			if op.Text != nil {
				sz := JSONEncodedStringLen(*op.Text)
				slots = append(slots, textSlot{kind: "action_output", actionIdx: i, outIdx: j, size: sz})
				textSum += sz
			}
			if op.Data != nil {
				actionHeaderSum += ApproxJSONValueEncodedLen(op.Data, maxBytes)
			}
		}
	}

	runningTotal := fixedEst + contentOverhead + actionHeaderSum + argSum + textSum

	// Fast path: conservative estimate fits -> single confirming marshal.
	if runningTotal <= maxBytes {
		b, err := marshalEnvelope()
		if err == nil && len(b) <= maxBytes {
			return b, nil
		}
	}

	const safetyMargin = 16 << 10
	targetBytes := maxBytes - safetyMargin
	if targetBytes < 4096 {
		targetBytes = maxBytes / 2
	}

	// Phase 1: replace oversized Action.Arguments (> 256 encoded bytes) and
	// record modified_fields["arguments"].
	if runningTotal > targetBytes && len(step.Actions) > 0 {
		for i := range step.Actions {
			if argLens[i] > 256 && len(step.Actions[i].Arguments) > 0 {
				origBytes := int64(argLens[i])
				if argLens[i] <= maxBytes {
					if ab, err := json.Marshal(step.Actions[i].Arguments); err == nil {
						origBytes = int64(len(ab))
					}
				}
				step.Actions[i].Arguments = map[string]any{"_truncated": true}
				step.Actions[i].ModifiedFields = recordFieldTruncation(
					step.Actions[i].ModifiedFields, "arguments", origBytes, "head",
				)
				const replacementLen = 128
				runningTotal -= argLens[i] - replacementLen
				argLens[i] = replacementLen
			}
		}
	}

	// Phase 2: water-fill shrink text fields across ContentPart.Text,
	// ContentPart.Reasoning.Text, and Action.Output[].Text, recording
	// modified_fields on each truncated part.
	if runningTotal > targetBytes && len(slots) > 0 {
		minFieldEnc := len(TruncationMarker) + 32
		var shrinkable []textSlot
		shrinkSum := 0
		for _, sl := range slots {
			if sl.size > minFieldEnc {
				shrinkable = append(shrinkable, sl)
				shrinkSum += sl.size
			}
		}
		if len(shrinkable) > 0 {
			sizes := make([]int, len(shrinkable))
			for i, sl := range shrinkable {
				sizes[i] = sl.size
			}
			nonShrinkTotal := runningTotal - shrinkSum
			textBudget := targetBytes - nonShrinkTotal
			capPerField := computeWaterFillCap(sizes, textBudget, minFieldEnc)
			for _, sl := range shrinkable {
				if sl.size <= capPerField {
					continue
				}
				switch sl.kind {
				case "content_text":
					origText := *step.Content[sl.partIdx].Text
					trimmed, changed := TruncateToEncodedBudget(origText, capPerField)
					if changed {
						step.Content[sl.partIdx].Text = &trimmed
						step.Content[sl.partIdx].ModifiedFields = recordFieldTruncation(
							step.Content[sl.partIdx].ModifiedFields, "text", int64(len(origText)), "head",
						)
						runningTotal -= sl.size - JSONEncodedStringLen(trimmed)
					}
				case "content_reasoning":
					origText := *step.Content[sl.partIdx].Reasoning.Text
					trimmed, changed := TruncateToEncodedBudget(origText, capPerField)
					if changed {
						rCopy := *step.Content[sl.partIdx].Reasoning
						rCopy.Text = &trimmed
						step.Content[sl.partIdx].Reasoning = &rCopy
						step.Content[sl.partIdx].ModifiedFields = recordFieldTruncation(
							step.Content[sl.partIdx].ModifiedFields, "reasoning.text", int64(len(origText)), "head",
						)
						runningTotal -= sl.size - JSONEncodedStringLen(trimmed)
					}
				case "action_output":
					origText := *step.Actions[sl.actionIdx].Output[sl.outIdx].Text
					trimmed, changed := TruncateToEncodedBudget(origText, capPerField)
					if changed {
						step.Actions[sl.actionIdx].Output[sl.outIdx].Text = &trimmed
						step.Actions[sl.actionIdx].Output[sl.outIdx].ModifiedFields = recordFieldTruncation(
							step.Actions[sl.actionIdx].Output[sl.outIdx].ModifiedFields, "text", int64(len(origText)), "head",
						)
						runningTotal -= sl.size - JSONEncodedStringLen(trimmed)
					}
				}
			}
		}
	}

	// Phase 3: drop excess Actions from the tail if count-driven overhead still
	// exceeds targetBytes, pruning matching inline action ContentPart markers
	// and recording step.ModifiedFields["actions"].
	if runningTotal > targetBytes && len(step.Actions) > 0 {
		origActionsBytes := int64(actionHeaderSum + argSum)
		for len(step.Actions) > 0 && runningTotal > targetBytes {
			idx := len(step.Actions) - 1
			a := step.Actions[idx]
			runningTotal -= 128 + JSONEncodedStringLen(a.ActionID) + JSONEncodedStringLen(a.Name) + argLens[idx]
			step.Actions = step.Actions[:idx]
		}
		filterActionMarkersV2(step)
		step.ModifiedFields = recordFieldTruncation(step.ModifiedFields, "actions", origActionsBytes, "head")
	}

	// Confirming full-envelope marshal.
	b, err := marshalEnvelope()
	if err == nil && len(b) <= maxBytes {
		return b, nil
	}

	// Stage 3 fallback: replace bulky content/actions with a compact truncated
	// marker while preserving step.Metrics and recording modified_fields.
	origContentBytes := int64(textSum + contentOverhead)
	step.Content = []atifv2.ContentPart{atifv2.TextPart(FallbackTruncatedStepMarker)}
	step.Actions = nil
	step.Citations = nil
	step.Extensions = nil
	if step.Model != nil && step.Model.Name != nil {
		m := CapIdentifier(*step.Model.Name, maxIdentifierBytes)
		step.Model = &atifv2.ModelMetadata{Name: &m}
	}
	step.ModifiedFields = recordFieldTruncation(nil, "content", origContentBytes, "head")
	return marshalEnvelope()
}

func filterActionMarkersV2(step *atifv2.Step) {
	if len(step.Content) == 0 {
		return
	}
	allowed := make(map[string]struct{}, len(step.Actions))
	for _, a := range step.Actions {
		allowed[a.ActionID] = struct{}{}
	}
	kept := step.Content[:0]
	for _, p := range step.Content {
		if p.Type == "action" && p.ActionID != nil {
			if _, ok := allowed[*p.ActionID]; !ok {
				continue
			}
		}
		kept = append(kept, p)
	}
	step.Content = kept
}

func degradeATIFV2Step(orig *atifv2.Step, prevStepID, maxIdentifierBytes int) *atifv2.Step {
	stepID := prevStepID + 1
	src := normalizeStepSource(orig.Source)
	out := &atifv2.Step{
		StepID:  stepID,
		Source:  src,
		Content: []atifv2.ContentPart{atifv2.TextPart(DegradedStepMarker)},
	}
	if orig.StartTime != nil {
		if ts := NormalizeTimestampStrict(*orig.StartTime); ts != "" {
			out.StartTime = &ts
		}
	}
	if orig.EndTime != nil {
		if ts := NormalizeTimestampStrict(*orig.EndTime); ts != "" {
			out.EndTime = &ts
		}
	}
	if src == "agent" {
		if orig.Model != nil && orig.Model.Name != nil && *orig.Model.Name != "" {
			m := CapIdentifier(*orig.Model.Name, maxIdentifierBytes)
			out.Model = &atifv2.ModelMetadata{Name: &m}
		}
		if orig.Metrics != nil {
			out.Metrics = sanitizeATIFV2Metrics(orig.Metrics)
		}
	}
	return out
}

func minimalATIFV2Step(stepID, prevStepID int, src string, metrics *atifv2.StepMetrics, maxIdentifierBytes int) *atifv2.Step {
	_ = maxIdentifierBytes
	if stepID <= prevStepID {
		stepID = prevStepID + 1
	}
	src = normalizeStepSource(src)
	out := &atifv2.Step{
		StepID:  stepID,
		Source:  src,
		Content: []atifv2.ContentPart{atifv2.TextPart(DegradedStepMarker)},
	}
	if src == "agent" && metrics != nil {
		out.Metrics = sanitizeATIFV2Metrics(metrics)
	}
	return out
}

// sanitizeATIFV2Metrics returns a schema-valid copy of orig enforcing ATIF v2.0
// inclusive token invariants (input_tokens >= cache_read_tokens + cache_write_tokens;
// output_tokens >= reasoning_tokens) and finite non-negative floats.
func sanitizeATIFV2Metrics(orig *atifv2.StepMetrics) *atifv2.StepMetrics {
	if orig == nil {
		return nil
	}
	m := &atifv2.StepMetrics{
		InputTokens:      NonNegPtr(orig.InputTokens),
		OutputTokens:     NonNegPtr(orig.OutputTokens),
		CacheReadTokens:  NonNegPtr(orig.CacheReadTokens),
		CacheWriteTokens: NonNegPtr(orig.CacheWriteTokens),
		ReasoningTokens:  NonNegPtr(orig.ReasoningTokens),
	}
	// Enforce inclusive invariant: input_tokens >= cache_read + cache_write.
	if m.InputTokens != nil {
		cacheSum := PtrVal(m.CacheReadTokens) + PtrVal(m.CacheWriteTokens)
		if *m.InputTokens < cacheSum {
			adjusted := cacheSum
			m.InputTokens = &adjusted
		}
	} else if m.CacheReadTokens != nil || m.CacheWriteTokens != nil {
		adjusted := PtrVal(m.CacheReadTokens) + PtrVal(m.CacheWriteTokens)
		m.InputTokens = &adjusted
	}
	// Enforce inclusive invariant: output_tokens >= reasoning_tokens.
	if m.ReasoningTokens != nil {
		if m.OutputTokens == nil || *m.OutputTokens < *m.ReasoningTokens {
			adjusted := *m.ReasoningTokens
			m.OutputTokens = &adjusted
		}
	}
	if orig.CostUSD != nil && !math.IsNaN(*orig.CostUSD) && !math.IsInf(*orig.CostUSD, 0) && *orig.CostUSD >= 0 {
		v := *orig.CostUSD
		m.CostUSD = &v
	}
	if orig.DurationMS != nil && !math.IsNaN(*orig.DurationMS) && !math.IsInf(*orig.DurationMS, 0) && *orig.DurationMS >= 0 {
		v := *orig.DurationMS
		m.DurationMS = &v
	}
	return m
}

func (e *EmitterV2) sanitizeSessionMetaV2ParseError(m *convert.SessionMetaV2) {
	if m.Stats == nil {
		return
	}
	pe, ok := m.Stats["parse_error"].(map[string]any)
	if !ok {
		return
	}
	if fe, ok := pe["first_error"].(string); ok && fe != "" {
		clean := SanitizeParseError(fe, e.base.cfg.WorkDir)
		if clean != fe {
			newStats := make(map[string]any, len(m.Stats))
			for k, v := range m.Stats {
				newStats[k] = v
			}
			newPE := make(map[string]any, len(pe))
			for k, v := range pe {
				newPE[k] = v
			}
			newPE["first_error"] = clean
			newStats["parse_error"] = newPE
			m.Stats = newStats
		}
	}
}

func (e *EmitterV2) degradeSessionMetaV2(orig convert.SessionMetaV2) convert.SessionMetaV2 {
	maxID := e.base.cfg.MaxIdentifierBytes
	relPath := orig.NativeRelativePath
	if telemetrycontract.ValidateTrajectoryRelativePath(e.base.cfg.Harness, relPath) != nil {
		relPath = e.base.defaultDegradedRelPath(orig.NativeRelativePath)
	}
	name := CapIdentifier(orig.Agent.Name, maxID)
	if name == "" {
		name = e.base.cfg.AgentName
	}
	ver := "unknown"
	if orig.Agent.Version != nil && *orig.Agent.Version != "" {
		ver = CapIdentifier(*orig.Agent.Version, maxID)
	}
	agent := atifv2.AgentMetadata{
		Name:    name,
		Version: &ver,
	}
	if orig.Agent.Model != nil && orig.Agent.Model.Name != nil && *orig.Agent.Model.Name != "" {
		mn := CapIdentifier(*orig.Agent.Model.Name, maxID)
		agent.Model = &atifv2.ModelMetadata{Name: &mn}
	}
	isSub := orig.IsSubagent
	var parentPtr *string
	if isSub {
		if orig.ParentSessionID != nil && *orig.ParentSessionID != "" {
			p := CapIdentifier(*orig.ParentSessionID, e.base.cfg.MaxSessionIDBytes)
			parentPtr = &p
		} else {
			isSub = false
		}
	}
	tid := orig.TrajectoryID
	if tid == "" {
		tid = orig.SessionID
	}
	tid = CapIdentifier(tid, e.base.cfg.MaxSessionIDBytes)
	out := convert.SessionMetaV2{
		SessionID:          orig.SessionID,
		TrajectoryID:       tid,
		NativeRelativePath: relPath,
		Agent:              agent,
		IsSubagent:         isSub,
		ParentSessionID:    parentPtr,
	}
	if orig.Stats != nil {
		if b, err := json.Marshal(orig.Stats); err == nil && len(b) <= telemetrycontract.MaxSessionMetaStatsBytes {
			out.Stats = orig.Stats
		}
	}
	return out
}

func (e *EmitterV2) minimalSessionMetaV2(deg convert.SessionMetaV2) convert.SessionMetaV2 {
	relPath := deg.NativeRelativePath
	if telemetrycontract.ValidateTrajectoryRelativePath(e.base.cfg.Harness, relPath) != nil {
		relPath = e.base.defaultDegradedRelPath(deg.NativeRelativePath)
	}
	ver := "unknown"
	return convert.SessionMetaV2{
		SessionID:          deg.SessionID,
		TrajectoryID:       deg.SessionID,
		NativeRelativePath: relPath,
		Agent: atifv2.AgentMetadata{
			Name:    e.base.cfg.AgentName,
			Version: &ver,
		},
	}
}
