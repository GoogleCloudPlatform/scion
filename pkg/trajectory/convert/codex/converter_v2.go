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

package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv2 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v2"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit"
)

// ParserVersionV2 is the ATIF-v2.0 converter parser version for Codex CLI.
const ParserVersionV2 = "codex-2"

// ConverterV2 converts Codex CLI rollout JSONL transcripts into Track 2 L1
// usage_records (byte-identical to codex-1) and native ATIF-v2.0 steps and
// session metadata (interface_version 2).
type ConverterV2 struct{}

// NewV2 returns a new ATIF-v2.0 Codex CLI converter.
func NewV2() *ConverterV2 { return &ConverterV2{} }

func init() {
	convert.Register(NewV2())
}

// Harness implements convert.Converter.
func (*ConverterV2) Harness() string { return HarnessName }

// ParserVersion implements convert.Converter.
func (*ConverterV2) ParserVersion() string { return ParserVersionV2 }

// ATIFSchemaVersion implements convert.Converter.
func (*ConverterV2) ATIFSchemaVersion() string { return telemetrycontract.ATIFSchemaVersionV20 }

func (st *fileState) sessions() *kit.SessionTracker {
	if st.emV2 != nil {
		return st.emV2.Sessions()
	}
	return st.em.Sessions()
}

func (st *fileState) emitUsage(rec telemetrycontract.UsageRecordInput) error {
	if st.emV2 != nil {
		return st.emV2.EmitUsage(rec)
	}
	return st.em.EmitUsage(rec)
}

// Convert streams usage_record, atif_v2_step, and v2 session_meta records for
// all Codex CLI rollout files in in.Files in deterministic order, sharing the
// native transcript parser core with codex-1.
func (c *ConverterV2) Convert(ctx context.Context, in convert.Input, emit func(convert.Record) error) error {
	if emit == nil {
		return fmt.Errorf("codex-2 converter: emit callback is nil")
	}

	explicitVer := kit.CapIdentifier(strings.TrimSpace(in.HarnessVersion), kit.DefaultMaxIdentifierBytes)
	sessions := kit.NewSessionTracker(0, explicitVer)

	emV2, err := kit.NewEmitterV2(kit.Config{
		Harness:       HarnessName,
		ParserVersion: ParserVersionV2,
		AgentName:     AgentName,
		WorkDir:       in.WorkDir,
		Sessions:      sessions,
	}, emit)
	if err != nil {
		return err
	}

	v1Core := &Converter{}
	files := kit.SortFiles(in.Files)
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if f.Reader == nil {
			continue
		}
		if err := v1Core.convertFile(ctx, nil, emV2, f, explicitVer); err != nil {
			return err
		}
	}

	return emV2.EmitAllSessionMetaV2(explicitVer, defaultSessionStatKeys)
}

func (st *fileState) emitSimpleStepV2(sid, source, lineTS, text string) error {
	origBytes := int64(len(text))
	trimmed, wasTrunc := kit.TruncateText(text, maxPendingTextBytes)
	part := atifv2.TextPart(trimmed)
	if wasTrunc {
		strat := "head"
		part.ModifiedFields = map[string]atifv2.FieldModification{
			"text": {
				Truncation: &atifv2.TruncationInfo{
					OriginalBytes: &origBytes,
					Strategy:      &strat,
				},
			},
		}
	}
	step := &atifv2.Step{
		StepID:    st.sessions().NextStepID(sid),
		Source:    source,
		StartTime: kit.OptStrPtr(lineTS),
		Content:   []atifv2.ContentPart{part},
	}
	return st.emV2.EmitStepV2(sid, sid, step)
}

type compactionPayload struct {
	Message      kit.FlexString   `json:"message"`
	Summary      kit.FlexString   `json:"summary"`
	Trigger      kit.FlexString   `json:"trigger"`
	TokensBefore kit.FlexInt64Ptr `json:"tokens_before"`
	TokensAfter  kit.FlexInt64Ptr `json:"tokens_after"`
}

type pendingCompactionV2 struct {
	fromEventMsg bool
	lineTS       string
	summary      string
	trigger      string
	tokensBefore *int64
	tokensAfter  *int64
}

func parseCompactionPayload(rawPayload json.RawMessage, lineTS string, fromEventMsg bool) *pendingCompactionV2 {
	var cp compactionPayload
	_ = kit.DecodeJSONObjectIfObject(rawPayload, &cp)

	pc := &pendingCompactionV2{
		fromEventMsg: fromEventMsg,
		lineTS:       lineTS,
		summary:      kit.FirstNonEmpty(strings.TrimSpace(string(cp.Summary)), strings.TrimSpace(string(cp.Message))),
		trigger:      strings.TrimSpace(string(cp.Trigger)),
	}
	if cp.TokensBefore.Val != nil && *cp.TokensBefore.Val >= 0 {
		v := *cp.TokensBefore.Val
		pc.tokensBefore = &v
	}
	if cp.TokensAfter.Val != nil && *cp.TokensAfter.Val >= 0 {
		v := *cp.TokensAfter.Val
		pc.tokensAfter = &v
	}
	return pc
}

func (st *fileState) handleCompactionV2(rawPayload json.RawMessage, lineTS string, fromEventMsg bool) error {
	if err := st.flushPendingAgent(); err != nil {
		return err
	}
	incoming := parseCompactionPayload(rawPayload, lineTS, fromEventMsg)
	if st.pendingCompaction != nil {
		// Pair top-level "compacted" with its adjacent "event_msg/context_compacted"
		// into a single compaction step, preferring canonical fields from "compacted".
		if st.pendingCompaction.fromEventMsg != fromEventMsg {
			st.mergePendingCompactionV2(incoming)
			return st.flushPendingCompactionV2()
		}
		if err := st.flushPendingCompactionV2(); err != nil {
			return err
		}
	}
	st.pendingCompaction = incoming
	return nil
}

func (st *fileState) mergePendingCompactionV2(incoming *pendingCompactionV2) {
	dst := st.pendingCompaction
	if dst == nil || incoming == nil {
		return
	}
	// Prefer non-empty fields from top-level "compacted" over "context_compacted".
	preferIncoming := dst.fromEventMsg && !incoming.fromEventMsg
	if incoming.summary != "" && (dst.summary == "" || preferIncoming) {
		dst.summary = incoming.summary
	}
	if incoming.trigger != "" && (dst.trigger == "" || preferIncoming) {
		dst.trigger = incoming.trigger
	}
	if incoming.tokensBefore != nil && (dst.tokensBefore == nil || preferIncoming) {
		v := *incoming.tokensBefore
		dst.tokensBefore = &v
	}
	if incoming.tokensAfter != nil && (dst.tokensAfter == nil || preferIncoming) {
		v := *incoming.tokensAfter
		dst.tokensAfter = &v
	}
	if dst.lineTS == "" && incoming.lineTS != "" {
		dst.lineTS = incoming.lineTS
	}
}

func (st *fileState) flushPendingCompactionV2() error {
	pc := st.pendingCompaction
	st.pendingCompaction = nil
	if pc == nil || st.emV2 == nil {
		return nil
	}

	origBytes := int64(len(pc.summary))
	summaryText, wasTrunc := kit.TruncateText(pc.summary, maxPendingTextBytes)

	part := atifv2.TextPart(summaryText)
	if wasTrunc {
		strat := "head"
		part.ModifiedFields = map[string]atifv2.FieldModification{
			"text": {
				Truncation: &atifv2.TruncationInfo{
					OriginalBytes: &origBytes,
					Strategy:      &strat,
				},
			},
		}
	}

	comp := &atifv2.CompactionInfo{}
	if summaryText != "" {
		s := summaryText
		comp.Summary = &s
	}
	if pc.trigger != "" {
		t := kit.CapIdentifier(pc.trigger, kit.DefaultMaxIdentifierBytes)
		comp.Trigger = &t
	}
	if pc.tokensBefore != nil {
		v := *pc.tokensBefore
		comp.TokensBefore = &v
	}
	if pc.tokensAfter != nil {
		v := *pc.tokensAfter
		comp.TokensAfter = &v
	}

	sess := st.ensureSession()
	step := &atifv2.Step{
		StepID:     st.sessions().NextStepID(sess.SessionID),
		Source:     "system",
		StartTime:  kit.OptStrPtr(pc.lineTS),
		Compaction: comp,
		Content:    []atifv2.ContentPart{part},
	}
	return st.emV2.EmitStepV2(sess.SessionID, sess.SessionID, step)
}

func (st *fileState) emitStandaloneToolOutputV2(sid, callID, outText, lineTS string, isErr bool) error {
	if callID == "" {
		callID = fmt.Sprintf("call_%d", st.lineNo)
	}
	execEnv := "environment"
	act := atifv2.Action{
		ActionID: callID,
		Name:     "tool_output",
		Executor: &execEnv,
		EndTime:  kit.OptStrPtr(lineTS),
	}
	if outText != "" {
		act.Output = []atifv2.OutputContentPart{atifv2.OutputTextPart(outText)}
	}
	if isErr {
		errored := true
		act.Errored = &errored
		if errMsg, _ := kit.TruncateText(outText, 512); errMsg != "" {
			act.Error = &atifv2.ErrorInfo{Message: &errMsg}
		}
	}
	step := &atifv2.Step{
		StepID:    st.sessions().NextStepID(sid),
		Source:    "agent",
		StartTime: kit.OptStrPtr(lineTS),
		EndTime:   kit.OptStrPtr(lineTS),
		Content:   []atifv2.ContentPart{atifv2.ActionPart(callID)},
		Actions:   []atifv2.Action{act},
	}
	return st.emV2.EmitStepV2(sid, sid, step)
}

func (st *fileState) flushPendingAgentV2(sess *kit.Session, p *pendingAgentStep) error {
	var content []atifv2.ContentPart

	if len(p.reasoning) > 0 {
		rawReason := strings.Join(p.reasoning, "\n")
		origBytes := int64(len(rawReason))
		rText, rTrunc := kit.TruncateText(rawReason, maxPendingTextBytes)
		rp := atifv2.ReasoningPart(atifv2.ReasoningContent{Text: &rText})
		if rTrunc {
			strat := "head"
			rp.ModifiedFields = map[string]atifv2.FieldModification{
				"reasoning.text": {
					Truncation: &atifv2.TruncationInfo{
						OriginalBytes: &origBytes,
						Strategy:      &strat,
					},
				},
			}
		}
		content = append(content, rp)
	}

	rawMsg := strings.Join(p.texts, "\n")
	if rawMsg != "" || (len(content) == 0 && len(p.toolCalls) == 0 && len(p.observations) == 0) {
		origBytes := int64(len(rawMsg))
		msgText, msgTrunc := kit.TruncateText(rawMsg, maxPendingTextBytes)
		tp := atifv2.TextPart(msgText)
		if msgTrunc {
			strat := "head"
			tp.ModifiedFields = map[string]atifv2.FieldModification{
				"text": {
					Truncation: &atifv2.TruncationInfo{
						OriginalBytes: &origBytes,
						Strategy:      &strat,
					},
				},
			}
		}
		content = append(content, tp)
	}

	// Index observations by source_call_id so each tool call pairs cleanly with
	// its output while preserving any unpaired observations.
	obsByCallID := make(map[string][]int, len(p.observations))
	usedObs := make([]bool, len(p.observations))
	for i, obs := range p.observations {
		if obs.SourceCallID != nil && *obs.SourceCallID != "" {
			obsByCallID[*obs.SourceCallID] = append(obsByCallID[*obs.SourceCallID], i)
		}
	}

	endTime := p.endTimestamp
	var actions []atifv2.Action
	if len(p.toolCalls) > 0 || len(p.observations) > 0 {
		actions = make([]atifv2.Action, 0, len(p.toolCalls)+len(p.observations))
	}

	for i, tc := range p.toolCalls {
		exec := "environment"
		var startTS string
		if i < len(p.toolCallMeta) {
			if p.toolCallMeta[i].executor != "" {
				exec = p.toolCallMeta[i].executor
			}
			startTS = p.toolCallMeta[i].startTS
		}
		execCopy := exec
		act := atifv2.Action{
			ActionID:  tc.ToolCallID,
			Name:      tc.FunctionName,
			Executor:  &execCopy,
			Arguments: tc.Arguments,
			StartTime: kit.OptStrPtr(startTS),
		}

		if idxs := obsByCallID[tc.ToolCallID]; len(idxs) > 0 {
			var outParts []atifv2.OutputContentPart
			var errText string
			var anyErr bool
			for _, oi := range idxs {
				usedObs[oi] = true
				obs := p.observations[oi]
				var outText string
				if obs.Content != nil && !obs.Content.IsParts {
					outText = obs.Content.Text
				}
				if outText != "" {
					outParts = append(outParts, atifv2.OutputTextPart(outText))
				}
				if oi < len(p.obsMeta) {
					if p.obsMeta[oi].endTS != "" {
						ts := p.obsMeta[oi].endTS
						act.EndTime = &ts
						endTime = ts
					}
					if p.obsMeta[oi].isError {
						anyErr = true
						if errText == "" {
							errText = outText
						}
					}
				}
			}
			if len(outParts) > 0 {
				act.Output = outParts
			}
			if anyErr {
				errored := true
				act.Errored = &errored
				if errMsg, _ := kit.TruncateText(errText, 512); errMsg != "" {
					act.Error = &atifv2.ErrorInfo{Message: &errMsg}
				}
			}
		}

		content = append(content, atifv2.ActionPart(act.ActionID))
		actions = append(actions, act)
	}

	// Preserve any unpaired observations as actions so no tool output is dropped.
	for oi, obs := range p.observations {
		if usedObs[oi] {
			continue
		}
		callID := ""
		if obs.SourceCallID != nil {
			callID = *obs.SourceCallID
		}
		if callID == "" {
			callID = fmt.Sprintf("obs_%d_%d", st.lineNo, oi+1)
		}
		execEnv := "environment"
		act := atifv2.Action{
			ActionID: callID,
			Name:     "tool_output",
			Executor: &execEnv,
		}
		var outText string
		if obs.Content != nil && !obs.Content.IsParts {
			outText = obs.Content.Text
		}
		if outText != "" {
			act.Output = []atifv2.OutputContentPart{atifv2.OutputTextPart(outText)}
		}
		if oi < len(p.obsMeta) {
			if p.obsMeta[oi].endTS != "" {
				ts := p.obsMeta[oi].endTS
				act.EndTime = &ts
				endTime = ts
			}
			if p.obsMeta[oi].isError {
				errored := true
				act.Errored = &errored
				if errMsg, _ := kit.TruncateText(outText, 512); errMsg != "" {
					act.Error = &atifv2.ErrorInfo{Message: &errMsg}
				}
			}
		}
		content = append(content, atifv2.ActionPart(act.ActionID))
		actions = append(actions, act)
	}

	var model *atifv2.ModelMetadata
	if p.model != "" {
		mn := p.model
		model = &atifv2.ModelMetadata{Name: &mn}
	}

	step := &atifv2.Step{
		StepID:    st.sessions().NextStepID(sess.SessionID),
		Source:    "agent",
		StartTime: kit.OptStrPtr(p.timestamp),
		EndTime:   kit.OptStrPtr(endTime),
		Model:     model,
		Content:   content,
		Actions:   actions,
		Metrics:   p.metricsV2,
	}
	return st.emV2.EmitStepV2(sess.SessionID, sess.SessionID, step)
}

func buildATIFV2Metrics(rec *telemetrycontract.UsageRecordInput, responseID string) *atifv2.StepMetrics {
	if rec == nil {
		return nil
	}
	hasInput := rec.Input != nil || rec.CacheRead != nil || rec.CacheWrite != nil
	hasOutput := rec.Output != nil
	hasCacheRead := rec.CacheRead != nil
	hasCacheWrite := rec.CacheWrite != nil
	hasReasoning := rec.Reasoning != nil
	hasCost := rec.ReportedCostMicros != nil
	if !hasInput && !hasOutput && !hasCacheRead && !hasCacheWrite && !hasReasoning && !hasCost {
		return nil
	}

	m := &atifv2.StepMetrics{}
	if hasInput {
		// ATIF v2.0 input_tokens is inclusive of cache_read_tokens and cache_write_tokens.
		inVal := kit.PtrVal(rec.Input)
		crVal := kit.PtrVal(rec.CacheRead)
		cwVal := kit.PtrVal(rec.CacheWrite)
		if crVal <= math.MaxInt64-inVal && cwVal <= math.MaxInt64-(inVal+crVal) {
			inclusive := inVal + crVal + cwVal
			m.InputTokens = &inclusive
		}
	}
	if hasOutput {
		out := *rec.Output
		if hasReasoning && out < *rec.Reasoning {
			out = *rec.Reasoning
		}
		m.OutputTokens = &out
	} else if hasReasoning {
		r := *rec.Reasoning
		m.OutputTokens = &r
	}
	if hasCacheRead {
		cr := *rec.CacheRead
		m.CacheReadTokens = &cr
	}
	if hasCacheWrite {
		cw := *rec.CacheWrite
		m.CacheWriteTokens = &cw
	}
	if hasReasoning {
		r := *rec.Reasoning
		m.ReasoningTokens = &r
	}
	if hasCost {
		c := float64(*rec.ReportedCostMicros) / 1e6
		m.CostUSD = &c
	}
	if respID := strings.TrimSpace(responseID); respID != "" {
		rid := kit.CapIdentifier(respID, kit.DefaultMaxIdentifierBytes)
		m.ResponseID = &rid
	}
	return m
}

func isToolErrorStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "error", "failed", "failure", "cancelled", "canceled":
		return true
	default:
		return false
	}
}

func hasNonZeroExitCode(out string) bool {
	trimmed := strings.TrimSpace(out)
	const prefix = "Exit code: "
	if !strings.HasPrefix(trimmed, prefix) {
		return false
	}
	rest := trimmed[len(prefix):]
	end := 0
	for end < len(rest) && ((rest[end] >= '0' && rest[end] <= '9') || (end == 0 && rest[end] == '-')) {
		end++
	}
	if end == 0 {
		return false
	}
	code, err := strconv.Atoi(rest[:end])
	return err == nil && code != 0
}
