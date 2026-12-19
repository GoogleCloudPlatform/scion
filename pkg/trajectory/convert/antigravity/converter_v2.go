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

package antigravity

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv2 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v2"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit"
)

const (
	// ParserVersionV2 is the ATIF-v2.0 converter parser version for Antigravity.
	ParserVersionV2 = "antigravity-2"

	// maxFieldTextBytesV2 caps individual text/reasoning/output fields before
	// EmitterV2 envelope budgeting so single huge blocks degrade predictably
	// with rune-safe truncation and recorded modified_fields.
	maxFieldTextBytesV2 = 256 << 10 // 256 KiB

	// maxErrorInfoBytesV2 caps ErrorInfo.Message strings.
	maxErrorInfoBytesV2 = 512
)

func init() {
	convert.Register(NewV2())
}

// ConverterV2 converts Antigravity SQLite conversation snapshots and
// transcript_full.jsonl files into Track 2 L1 usage_records (byte-identical to
// antigravity-1) and native ATIF-v2.0 steps and session metadata
// (interface_version 2).
type ConverterV2 struct {
	opts Options
}

// NewV2 returns a new ATIF-v2.0 Antigravity converter with default options.
func NewV2() *ConverterV2 { return &ConverterV2{} }

// NewV2WithOptions returns a new ATIF-v2.0 Antigravity converter with custom options.
func NewV2WithOptions(opts Options) *ConverterV2 { return &ConverterV2{opts: opts} }

// Harness implements convert.Converter.
func (*ConverterV2) Harness() string { return HarnessName }

// ParserVersion implements convert.Converter.
func (*ConverterV2) ParserVersion() string { return ParserVersionV2 }

// ATIFSchemaVersion implements convert.Converter.
func (*ConverterV2) ATIFSchemaVersion() string { return telemetrycontract.ATIFSchemaVersionV20 }

// Convert streams usage_record, atif_v2_step, and v2 session_meta records for
// all Antigravity artifacts in in.Files in deterministic order, sharing
// snapshot materialization and agydecode DB decoding with antigravity-1.
func (c *ConverterV2) Convert(ctx context.Context, in convert.Input, emit func(convert.Record) error) error {
	if emit == nil {
		return fmt.Errorf("antigravity-2 converter: emit callback is nil")
	}
	em, err := kit.NewEmitterV2(kit.Config{
		Harness:       HarnessName,
		ParserVersion: ParserVersionV2,
		AgentName:     HarnessName,
		WorkDir:       in.WorkDir,
	}, emit)
	if err != nil {
		return err
	}

	agentVersion, err := runConvert(ctx, in, em, c.opts, func(
		ctx context.Context,
		sess *kit.Session,
		file convert.File,
		dbUsageByIdx map[int64][]dbStepUsage,
		emittedKeys *kit.BoundedSet,
	) error {
		return c.processTranscriptFileV2(ctx, em, sess, file, dbUsageByIdx, emittedKeys)
	})
	if err != nil {
		return err
	}
	return em.EmitAllSessionMetaV2(agentVersion, nil)
}

type pendingAgentStepV2 struct {
	step             *atifv2.Step
	nextObsActionIdx int
	obsResultCount   int
	bufferedBytes    int
}

func makeTextPartV2(text string) atifv2.ContentPart {
	origBytes := int64(len(text))
	trimmed, wasTrunc := kit.TruncateText(text, maxFieldTextBytesV2)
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
	return part
}

func makeReasoningPartV2(text string) atifv2.ContentPart {
	origBytes := int64(len(text))
	trimmed, wasTrunc := kit.TruncateText(text, maxFieldTextBytesV2)
	part := atifv2.ReasoningPart(atifv2.ReasoningContent{Text: &trimmed})
	if wasTrunc {
		strat := "head"
		part.ModifiedFields = map[string]atifv2.FieldModification{
			"reasoning.text": {
				Truncation: &atifv2.TruncationInfo{
					OriginalBytes: &origBytes,
					Strategy:      &strat,
				},
			},
		}
	}
	return part
}

func makeOutputTextPartV2(text string) atifv2.OutputContentPart {
	origBytes := int64(len(text))
	trimmed, wasTrunc := kit.TruncateText(text, maxFieldTextBytesV2)
	part := atifv2.OutputTextPart(trimmed)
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
	return part
}

func (c *ConverterV2) processTranscriptFileV2(
	ctx context.Context,
	em *kit.EmitterV2,
	sess *kit.Session,
	file convert.File,
	dbUsageByIdx map[int64][]dbStepUsage,
	emittedKeys *kit.BoundedSet,
) error {
	if file.Reader == nil {
		return nil
	}

	br := bufio.NewReaderSize(file.Reader, 64*1024)
	var (
		lineNo            int
		pendingSnaps      []pendingSnapshot
		pendingSnapsBytes int
		pendingAgent      *pendingAgentStepV2
	)

	flushPendingAgent := func() error {
		if pendingAgent == nil {
			return nil
		}
		step := pendingAgent.step
		pendingAgent = nil
		return em.EmitStepV2(sess.SessionID, sess.SessionID, step)
	}

	emitTranscriptRecord := func(rec transcriptLine) error {
		ts := parseTranscriptTimestamp(rec.CreatedAt)
		typ := strings.ToUpper(strings.TrimSpace(string(rec.Type)))
		src := strings.ToUpper(strings.TrimSpace(string(rec.Source)))

		switch {
		case typ == "USER_INPUT" || (typ == "" && src == "USER_EXPLICIT"):
			if err := flushPendingAgent(); err != nil {
				return err
			}
			text := extractTranscriptContent(rec.Content)
			step := &atifv2.Step{
				StepID:    em.Sessions().NextStepID(sess.SessionID),
				Source:    "user",
				StartTime: kit.OptStrPtr(ts),
				Content:   []atifv2.ContentPart{makeTextPartV2(text)},
			}
			return em.EmitStepV2(sess.SessionID, sess.SessionID, step)

		case typ == "PLANNER_RESPONSE":
			if err := flushPendingAgent(); err != nil {
				return err
			}
			text := extractTranscriptContent(rec.Content)
			thinking := string(rec.Thinking)
			rawModel := kit.CapIdentifier(strings.TrimSpace(string(rec.Model)), kit.DefaultMaxIdentifierBytes)
			if rawModel != "" && sess.DefaultModel == "" {
				sess.DefaultModel = rawModel
			}

			var stepIdx int64
			if rec.StepIndex.Val != nil {
				stepIdx = *rec.StepIndex.Val
			}
			toolCalls, _ := parseTranscriptToolCalls(rec.ToolCalls, stepIdx)

			var content []atifv2.ContentPart
			if thinking != "" {
				content = append(content, makeReasoningPartV2(thinking))
			}
			if text != "" || (len(content) == 0 && len(toolCalls) == 0) {
				content = append(content, makeTextPartV2(text))
			}

			var actions []atifv2.Action
			if len(toolCalls) > 0 {
				actions = make([]atifv2.Action, 0, len(toolCalls))
				execEnv := "environment"
				for _, tc := range toolCalls {
					content = append(content, atifv2.ActionPart(tc.ToolCallID))
					actions = append(actions, atifv2.Action{
						ActionID:  tc.ToolCallID,
						Name:      tc.FunctionName,
						Executor:  &execEnv,
						Arguments: tc.Arguments,
					})
				}
			}

			var model *atifv2.ModelMetadata
			if rawModel != "" {
				m := rawModel
				model = &atifv2.ModelMetadata{Name: &m}
			}

			var metrics *atifv2.StepMetrics
			if rec.StepIndex.Val != nil && len(dbUsageByIdx) > 0 {
				if usages, ok := dbUsageByIdx[*rec.StepIndex.Val]; ok && len(usages) > 0 {
					metrics = buildDBStepMetricsV2(usages)
					if model == nil && usages[0].model != "" && usages[0].model != "unknown" {
						m := usages[0].model
						model = &atifv2.ModelMetadata{Name: &m}
					}
					// Consume once so a replay/duplicate cannot attach twice.
					delete(dbUsageByIdx, *rec.StepIndex.Val)
				}
			}

			step := &atifv2.Step{
				StepID:    em.Sessions().NextStepID(sess.SessionID),
				Source:    "agent",
				StartTime: kit.OptStrPtr(ts),
				Model:     model,
				Content:   content,
				Actions:   actions,
				Metrics:   metrics,
			}

			if len(actions) > 0 {
				pendingAgent = &pendingAgentStepV2{
					step:          step,
					bufferedBytes: len(text) + len(thinking),
				}
				return nil
			}
			return em.EmitStepV2(sess.SessionID, sess.SessionID, step)

		default:
			// Tool observation / GENERIC / system output.
			obsText := formatObservationContent(rec)
			errText := strings.TrimSpace(string(rec.Error))
			isErr := errText != "" || (rec.ExitCode.Val != nil && *rec.ExitCode.Val != 0)

			if pendingAgent != nil {
				if pendingAgent.obsResultCount < maxObsResultsPerStep &&
					len(obsText) <= telemetrycontract.MaxNormalizerLineBytes &&
					pendingAgent.bufferedBytes+len(obsText) <= maxPendingTranscriptBytes &&
					pendingAgent.nextObsActionIdx < len(pendingAgent.step.Actions) {
					act := &pendingAgent.step.Actions[pendingAgent.nextObsActionIdx]
					if obsText != "" {
						act.Output = append(act.Output, makeOutputTextPartV2(obsText))
					}
					if ts != "" {
						tsCopy := ts
						act.EndTime = &tsCopy
						pendingAgent.step.EndTime = &tsCopy
					}
					if isErr {
						errored := true
						act.Errored = &errored
						rawErr := errText
						if rawErr == "" {
							rawErr = obsText
						}
						if errMsg, _ := kit.TruncateText(rawErr, maxErrorInfoBytesV2); errMsg != "" {
							act.Error = &atifv2.ErrorInfo{Message: &errMsg}
						}
					}
					pendingAgent.nextObsActionIdx++
					pendingAgent.obsResultCount++
					pendingAgent.bufferedBytes += len(obsText)
					return nil
				}
				if pendingAgent.obsResultCount >= maxObsResultsPerStep ||
					len(obsText) > telemetrycontract.MaxNormalizerLineBytes ||
					pendingAgent.bufferedBytes+len(obsText) > maxPendingTranscriptBytes {
					sess.AddStat("pending_buffer_evictions", 1)
				}
			}
			if err := flushPendingAgent(); err != nil {
				return err
			}
			if obsText == "" && typ == "" {
				return nil
			}
			stepSource := "agent"
			if src == "SYSTEM" {
				stepSource = "system"
			}
			step := &atifv2.Step{
				StepID:    em.Sessions().NextStepID(sess.SessionID),
				Source:    stepSource,
				StartTime: kit.OptStrPtr(ts),
				Content:   []atifv2.ContentPart{makeTextPartV2(obsText)},
			}
			if isErr {
				rawErr := errText
				if rawErr == "" {
					rawErr = obsText
				}
				if errMsg, _ := kit.TruncateText(rawErr, maxErrorInfoBytesV2); errMsg != "" {
					step.Error = &atifv2.ErrorInfo{Message: &errMsg}
				}
			}
			return em.EmitStepV2(sess.SessionID, sess.SessionID, step)
		}
	}

	dedupeKeyString := func(k snapshotKey) string {
		return fmt.Sprintf("%t:%d:%s:%s", k.hasIndex, k.stepIdx, k.typ, k.source)
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		rawLine, truncated, rerr := readBoundedLine(br, maxTranscriptLineBytes)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return fmt.Errorf("read transcript %s: %w", file.NativeRelativePath, rerr)
		}
		if len(rawLine) == 0 && errors.Is(rerr, io.EOF) {
			break
		}
		lineNo++
		if truncated {
			sess.RecordParseError(fmt.Sprintf("transcript line %d: line exceeds %d byte limit", lineNo, maxTranscriptLineBytes))
			if errors.Is(rerr, io.EOF) {
				break
			}
			continue
		}
		trimmed := bytes.TrimSpace(rawLine)
		if len(trimmed) == 0 {
			if errors.Is(rerr, io.EOF) {
				break
			}
			continue
		}

		var rec transcriptLine
		if err := json.Unmarshal(trimmed, &rec); err != nil {
			sess.RecordParseError(fmt.Sprintf("transcript line %d: %v", lineNo, err))
			if errors.Is(rerr, io.EOF) {
				break
			}
			continue
		}

		key := snapshotKey{
			hasIndex: rec.StepIndex.Val != nil,
			typ:      strings.ToUpper(strings.TrimSpace(string(rec.Type))),
			source:   strings.ToUpper(strings.TrimSpace(string(rec.Source))),
		}
		if rec.StepIndex.Val != nil {
			key.stepIdx = *rec.StepIndex.Val
		}
		status := strings.ToUpper(strings.TrimSpace(string(rec.Status)))

		if key.hasIndex && (status == "RUNNING" || status == "PENDING") {
			if emittedKeys.Has(dedupeKeyString(key)) {
				if errors.Is(rerr, io.EOF) {
					break
				}
				continue
			}
			lineSize := len(trimmed)
			replaced := false
			for i := range pendingSnaps {
				if pendingSnaps[i].key == key {
					pendingSnapsBytes -= pendingSnaps[i].size
					pendingSnaps[i].line = rec
					pendingSnaps[i].size = lineSize
					pendingSnapsBytes += lineSize
					replaced = true
					break
				}
			}
			if !replaced {
				for len(pendingSnaps) > 0 && (len(pendingSnaps) >= maxPendingSnapshots || pendingSnapsBytes+lineSize > maxPendingTranscriptBytes) {
					oldest := pendingSnaps[0]
					pendingSnaps = pendingSnaps[1:]
					pendingSnapsBytes -= oldest.size
					sess.AddStat("pending_buffer_evictions", 1)
					kStr := dedupeKeyString(oldest.key)
					if !emittedKeys.Has(kStr) {
						emittedKeys.Add(kStr)
						if err := emitTranscriptRecord(oldest.line); err != nil {
							return err
						}
					}
				}
				if lineSize > maxPendingTranscriptBytes/2 {
					kStr := dedupeKeyString(key)
					if !emittedKeys.Has(kStr) {
						emittedKeys.Add(kStr)
						if err := emitTranscriptRecord(rec); err != nil {
							return err
						}
					}
				} else {
					pendingSnaps = append(pendingSnaps, pendingSnapshot{key: key, line: rec, size: lineSize})
					pendingSnapsBytes += lineSize
				}
			}
		} else {
			if key.hasIndex {
				for i := range pendingSnaps {
					if pendingSnaps[i].key == key {
						pendingSnapsBytes -= pendingSnaps[i].size
						pendingSnaps = append(pendingSnaps[:i], pendingSnaps[i+1:]...)
						break
					}
				}
				kStr := dedupeKeyString(key)
				if emittedKeys.Has(kStr) {
					if errors.Is(rerr, io.EOF) {
						break
					}
					continue
				}
				emittedKeys.Add(kStr)
			}
			if err := emitTranscriptRecord(rec); err != nil {
				return err
			}
		}

		if errors.Is(rerr, io.EOF) {
			break
		}
	}

	if err := flushPendingAgent(); err != nil {
		return err
	}

	for _, ps := range pendingSnaps {
		kStr := dedupeKeyString(ps.key)
		if emittedKeys.Has(kStr) {
			continue
		}
		emittedKeys.Add(kStr)
		if err := emitTranscriptRecord(ps.line); err != nil {
			return err
		}
	}

	return flushPendingAgent()
}

func buildDBStepMetricsV2(usages []dbStepUsage) *atifv2.StepMetrics {
	if len(usages) == 0 {
		return nil
	}
	var (
		sumIn, sumOut, sumCR, sumCW, sumReas int64
		hasIn, hasOut, hasCR, hasCW, hasReas bool
		overflow                             bool
	)
	addChecked := func(dst *int64, src *int64, has *bool) {
		if src == nil || *src < 0 {
			return
		}
		if *dst > math.MaxInt64-*src {
			overflow = true
			return
		}
		*dst += *src
		*has = true
	}
	for _, u := range usages {
		addChecked(&sumIn, u.input, &hasIn)
		addChecked(&sumOut, u.output, &hasOut)
		addChecked(&sumCR, u.cacheRead, &hasCR)
		addChecked(&sumCW, u.cacheWrite, &hasCW)
		addChecked(&sumReas, u.reasoning, &hasReas)
	}
	if overflow || (!hasIn && !hasOut && !hasCR && !hasCW && !hasReas) {
		return nil
	}

	m := &atifv2.StepMetrics{}
	if hasIn || hasCR || hasCW {
		if sumIn <= math.MaxInt64-sumCR && sumIn+sumCR <= math.MaxInt64-sumCW {
			inclusiveIn := sumIn + sumCR + sumCW
			m.InputTokens = &inclusiveIn
		}
	}
	if hasOut || hasReas {
		out := sumOut
		if hasReas && (!hasOut || out < sumReas) {
			out = sumReas
		}
		m.OutputTokens = &out
	}
	if hasCR {
		cr := sumCR
		m.CacheReadTokens = &cr
	}
	if hasCW {
		cw := sumCW
		m.CacheWriteTokens = &cw
	}
	if hasReas {
		rt := sumReas
		m.ReasoningTokens = &rt
	}
	return m
}
