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
	"context"
	"fmt"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv2 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v2"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit"
)

// ParserVersionV2 is the ATIF-v2.0 converter parser version for Claude Code.
const ParserVersionV2 = "claude-2"

// ConverterV2 converts Claude Code JSONL transcripts into Track 2 L1
// usage_records (byte-identical to claude-1) and native ATIF-v2.0 steps and
// session metadata (interface_version 2).
type ConverterV2 struct{}

// NewV2 returns a new ATIF-v2.0 Claude Code converter.
func NewV2() *ConverterV2 {
	return &ConverterV2{}
}

func init() {
	convert.Register(NewV2())
}

// Harness implements convert.Converter.
func (*ConverterV2) Harness() string { return HarnessName }

// ParserVersion implements convert.Converter.
func (*ConverterV2) ParserVersion() string { return ParserVersionV2 }

// ATIFSchemaVersion implements convert.Converter.
func (*ConverterV2) ATIFSchemaVersion() string { return telemetrycontract.ATIFSchemaVersionV20 }

func (r *runSharedState) emitUsage(rec telemetrycontract.UsageRecordInput) error {
	if r.emitterV2 != nil {
		return r.emitterV2.EmitUsage(rec)
	}
	return r.emitter.EmitUsage(rec)
}

// Convert streams usage_record, atif_v2_step, and v2 session_meta records for
// all Claude Code JSONL files in in.Files in deterministic order, sharing the
// native transcript parser core with claude-1.
func (c *ConverterV2) Convert(ctx context.Context, in convert.Input, emit func(convert.Record) error) error {
	if emit == nil {
		return fmt.Errorf("claude-2 converter: emit callback is nil")
	}

	files := kit.SortFiles(in.Files)

	explicitVer := kit.CapIdentifier(in.HarnessVersion, maxIdentifierBytes)
	sessions := kit.NewSessionTracker(kit.DefaultMaxSessionsPerRun, explicitVer)
	runState := &runSharedState{
		explicitHarnessVersion: explicitVer,
		explicitForceUnverif:   !IsTestedHarnessVersion(in.HarnessVersion),
		sessions:               sessions,
		baseKeyFlags:           make(map[[16]byte]uint8),
	}

	resolveSession := func(sid string) *kit.Session {
		if sess := sessions.Get(sid); sess != nil {
			return sess
		}
		return runState.curSession
	}
	emitterV2, err := kit.NewEmitterV2(kit.Config{
		Harness:            HarnessName,
		ParserVersion:      ParserVersionV2,
		AgentName:          "claude-code",
		WorkDir:            in.WorkDir,
		Sessions:           sessions,
		ShapeGateRequestID: shapeGateRequestID,
		OnUnensuredSession: func(string, string) error { return nil },
		OnDegraded: func(sid string) {
			if s := resolveSession(sid); s != nil {
				s.DegradedRecords++
			}
		},
		OnParseError: func(sid, msg string) {
			if s := resolveSession(sid); s != nil {
				s.RecordParseError(msg)
			}
		},
		OnDuplicateUsage: func(sid string) {
			if s := resolveSession(sid); s != nil {
				s.DuplicateUsageSkipped++
			}
		},
		OnUsageEmitted: func(sid string) {
			if runState.curFile != nil && !runState.curFile.hasSessionFromEvent {
				runState.curFile.emittedUnderDefault = true
			}
			if s := resolveSession(sid); s != nil {
				s.UsageEmitted++
			}
		},
	}, emit)
	if err != nil {
		return err
	}
	runState.emitterV2 = emitterV2

	v1Core := &Converter{}
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if f.Reader == nil {
			continue
		}
		if err := v1Core.convertFile(ctx, f, runState); err != nil {
			return err
		}
	}

	return runState.emitterV2.EmitAllSessionMetaV2(runState.firstTranscriptVersion, claudeDefaultZeroStatKeys)
}

func (st *fileState) emitCompactionStepV2(ev *rawEvent) error {
	origBytes := int64(len(ev.Summary))
	summaryText, wasTrunc := kit.TruncateText(ev.Summary, maxFieldTextBytes)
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
	summaryCopy := summaryText
	step := &atifv2.Step{
		StepID:    st.nextStepID(),
		Source:    "system",
		StartTime: kit.OptStrPtr(kit.NormalizeTimestampStrict(ev.Timestamp)),
		Compaction: &atifv2.CompactionInfo{
			Summary: &summaryCopy,
		},
		Content: []atifv2.ContentPart{part},
	}
	return st.run.emitterV2.EmitStepV2(st.sessionID, st.sessionID, step)
}

func (st *fileState) emitUserStepV2(ev *rawEvent, text string) error {
	origBytes := int64(len(text))
	trimmed, wasTrunc := kit.TruncateText(text, maxFieldTextBytes)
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
		StepID:    st.nextStepID(),
		Source:    "user",
		StartTime: kit.OptStrPtr(kit.NormalizeTimestampStrict(ev.Timestamp)),
		Content:   []atifv2.ContentPart{part},
	}
	if ev.IsCompactSummary {
		summaryCopy := trimmed
		step.Compaction = &atifv2.CompactionInfo{
			Summary: &summaryCopy,
		}
	}
	return st.run.emitterV2.EmitStepV2(st.sessionID, st.sessionID, step)
}

func (st *fileState) flushTurnV2(turn *turnState) error {
	metrics := st.buildStepMetricsV2(turn.usageBaseKeys)

	var content []atifv2.ContentPart
	if len(turn.reasonPart) > 0 {
		rawReason := strings.Join(turn.reasonPart, "\n\n")
		origBytes := int64(len(rawReason))
		r, rTrunc := kit.TruncateText(rawReason, maxFieldTextBytes)
		rp := atifv2.ReasoningPart(atifv2.ReasoningContent{Text: &r})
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

	rawMsg := strings.Join(turn.textParts, "\n\n")
	if rawMsg != "" || (len(content) == 0 && len(turn.toolCalls) == 0) {
		origBytes := int64(len(rawMsg))
		msgText, msgTrunc := kit.TruncateText(rawMsg, maxFieldTextBytes)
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

	var actions []atifv2.Action
	endTime := turn.endTimestamp
	if len(turn.toolCalls) > 0 {
		actions = make([]atifv2.Action, 0, len(turn.toolCalls))
		execEnv := "environment"
		for _, tc := range turn.toolCalls {
			content = append(content, atifv2.ActionPart(tc.call.ToolCallID))
			act := atifv2.Action{
				ActionID:  tc.call.ToolCallID,
				Name:      tc.call.FunctionName,
				Executor:  &execEnv,
				Arguments: tc.call.Arguments,
			}
			if tc.resultTS != "" {
				ts := tc.resultTS
				act.EndTime = &ts
				endTime = ts
			}
			if tc.hasResult {
				var outText string
				if tc.result.Content != nil && !tc.result.Content.IsParts {
					outText = tc.result.Content.Text
				}
				if outText != "" {
					act.Output = []atifv2.OutputContentPart{atifv2.OutputTextPart(outText)}
				}
				if tc.isError {
					errored := true
					act.Errored = &errored
					errMsg := outText
					if len(errMsg) > 512 {
						errMsg = errMsg[:512]
					}
					if errMsg != "" {
						act.Error = &atifv2.ErrorInfo{Message: &errMsg}
					}
				}
			}
			actions = append(actions, act)
		}
	}

	var model *atifv2.ModelMetadata
	if turn.modelName != "" {
		mn := turn.modelName
		model = &atifv2.ModelMetadata{Name: &mn}
	}

	step := &atifv2.Step{
		StepID:     st.nextStepID(),
		Source:     "agent",
		StartTime:  kit.OptStrPtr(turn.timestamp),
		EndTime:    kit.OptStrPtr(endTime),
		Model:      model,
		Content:    content,
		Actions:    actions,
		StopReason: kit.OptStrPtr(turn.stopReason),
		Metrics:    metrics,
	}
	return st.run.emitterV2.EmitStepV2(st.sessionID, st.sessionID, step)
}

func (st *fileState) buildStepMetricsV2(usageBaseKeys []string) *atifv2.StepMetrics {
	if len(usageBaseKeys) == 0 {
		return nil
	}
	var (
		sumInput, sumOutput, sumCacheRead, sumCacheWrite, sumReasoning int64
		hasInput, hasOutput, hasCacheRead, hasCacheWrite, hasReasoning bool
		sumCostMicros                                                  int64
		hasCost                                                        bool
		allHaveCost                                                    = true
	)

	for _, bk := range usageBaseKeys {
		bh := kit.HashKey16(bk)
		if st.run.baseKeyFlags[bh]&baseKeyATIFEmitted != 0 {
			continue
		}
		entry, ok := st.usageByKey[bk]
		if !ok {
			continue
		}
		st.run.baseKeyFlags[bh] |= baseKeyATIFEmitted
		for _, r := range entry.records() {
			if r.Input != nil {
				sumInput += *r.Input
				hasInput = true
			}
			if r.Output != nil {
				sumOutput += *r.Output
				hasOutput = true
			}
			if r.CacheRead != nil {
				sumCacheRead += *r.CacheRead
				hasCacheRead = true
			}
			if r.CacheWrite != nil {
				sumCacheWrite += *r.CacheWrite
				hasCacheWrite = true
			}
			if r.Reasoning != nil {
				sumReasoning += *r.Reasoning
				hasReasoning = true
			}
			if r.ReportedCostMicros != nil {
				sumCostMicros += *r.ReportedCostMicros
				hasCost = true
			} else {
				allHaveCost = false
			}
		}
	}

	if !hasInput && !hasOutput && !hasCacheRead && !hasCacheWrite && !hasReasoning && !hasCost {
		return nil
	}

	m := &atifv2.StepMetrics{}
	if hasInput || hasCacheRead || hasCacheWrite {
		// ATIF v2.0 input_tokens is inclusive of cache_read_tokens and cache_write_tokens.
		inclusiveInput := sumInput + sumCacheRead + sumCacheWrite
		m.InputTokens = &inclusiveInput
	}
	if hasOutput {
		out := sumOutput
		if hasReasoning && out < sumReasoning {
			out = sumReasoning
		}
		m.OutputTokens = &out
	}
	if hasCacheRead {
		cr := sumCacheRead
		m.CacheReadTokens = &cr
	}
	if hasCacheWrite {
		cw := sumCacheWrite
		m.CacheWriteTokens = &cw
	}
	if hasReasoning {
		rt := sumReasoning
		m.ReasoningTokens = &rt
	}
	if hasCost && allHaveCost {
		costUSD := float64(sumCostMicros) / 1e6
		m.CostUSD = &costUSD
	}
	return m
}
