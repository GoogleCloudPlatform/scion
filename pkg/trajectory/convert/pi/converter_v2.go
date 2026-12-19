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

package pi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv2 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v2"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit"
)

const (
	// ParserVersionV2 is the ATIF-v2.0 converter parser version for Pi.
	ParserVersionV2 = "pi-2"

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

// ConverterV2 converts Pi JSONL session transcripts into Track 2 L1
// usage_records (byte-identical to pi-1) and native ATIF-v2.0 steps and
// session metadata (interface_version 2).
type ConverterV2 struct{}

// NewV2 returns a stateless ATIF-v2.0 Pi trajectory converter.
func NewV2() *ConverterV2 { return &ConverterV2{} }

// Harness implements convert.Converter.
func (*ConverterV2) Harness() string { return HarnessName }

// ParserVersion implements convert.Converter.
func (*ConverterV2) ParserVersion() string { return ParserVersionV2 }

// ATIFSchemaVersion implements convert.Converter.
func (*ConverterV2) ATIFSchemaVersion() string { return telemetrycontract.ATIFSchemaVersionV20 }

// Convert streams usage_record, atif_v2_step, and v2 session_meta records for
// all Pi JSONL files in in.Files in deterministic order, sharing the native
// transcript parser core, branch resolution, and offset handling with pi-1.
func (c *ConverterV2) Convert(ctx context.Context, in convert.Input, emit func(convert.Record) error) error {
	if emit == nil {
		return fmt.Errorf("pi-2 converter: emit callback is nil")
	}

	explicitVer := kit.CapIdentifier(strings.TrimSpace(in.HarnessVersion), kit.DefaultMaxIdentifierBytes)
	forceUnverified := explicitVer != "" && !kit.IsTestedHarnessVersion(explicitVer, testedPiVersionPatterns)

	sessions := kit.NewSessionTracker(0, explicitVer)
	em, err := kit.NewEmitterV2(kit.Config{
		Harness:       HarnessName,
		ParserVersion: ParserVersionV2,
		AgentName:     AgentName,
		WorkDir:       in.WorkDir,
		Sessions:      sessions,
	}, emit)
	if err != nil {
		return err
	}

	pass2 := func(ctx context.Context, relPath string, r io.Reader, sess *kit.Session, active *lineBitset, forceUnverified bool, replay *replayIDTracker, fileSeq int32) error {
		return runPass2ATIFV2(ctx, relPath, r, em, sess, active, forceUnverified, replay, fileSeq)
	}
	if err := runConvertFiles(ctx, in.Files, sessions, em, forceUnverified, pass2); err != nil {
		return err
	}

	return em.EmitAllSessionMetaV2(explicitVer, defaultSessionStatKeys)
}

func runPass2ATIFV2(
	ctx context.Context,
	relPath string,
	r io.Reader,
	em *kit.EmitterV2,
	sess *kit.Session,
	active *lineBitset,
	forceUnverified bool,
	replay *replayIDTracker,
	fileSeq int32,
) error {
	br := bufio.NewReaderSize(r, 64*1024)
	state := &atifV2StreamState{
		em:              em,
		sess:            sess,
		forceUnverified: forceUnverified,
		replay:          replay,
		fileSeq:         fileSeq,
	}

	lineIdx := 0
	for {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		line, _, tooLong, err := readLine(br, maxLineReadBytes)
		if err == io.EOF && len(line) == 0 {
			break
		}
		if err != nil && err != io.EOF {
			return fmt.Errorf("pi-2 converter: read %s (ATIF pass): %w", relPath, err)
		}
		lineIdx++

		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 || tooLong {
			if err == io.EOF {
				break
			}
			continue
		}

		var entry rawEntry
		if json.Unmarshal(trimmed, &entry) != nil {
			if err == io.EOF {
				break
			}
			continue
		}

		entryType := strings.TrimSpace(string(entry.Type))
		if entryType == "session" {
			if err == io.EOF {
				break
			}
			continue
		}

		if active != nil && !active.has(lineIdx) {
			sess.AddStat("abandoned_branch_entries_skipped", 1)
			if err == io.EOF {
				break
			}
			continue
		}

		if err := state.processEntry(&entry); err != nil {
			return err
		}

		if err == io.EOF {
			break
		}
	}

	return state.flushPending()
}

type atifV2StreamState struct {
	em               *kit.EmitterV2
	sess             *kit.Session
	forceUnverified  bool
	currentModel     string
	pendingStep      *atifv2.Step
	pendingActionIdx map[string]int
	pendingObsCount  int
	replay           *replayIDTracker
	fileSeq          int32
}

func (s *atifV2StreamState) flushPending() error {
	if s.pendingStep == nil {
		return nil
	}
	step := s.pendingStep
	s.pendingStep = nil
	s.pendingActionIdx = nil
	s.pendingObsCount = 0
	return s.em.EmitStepV2(s.sess.SessionID, s.sess.SessionID, step)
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

func parseFlexBool(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false
	}
	var b bool
	if json.Unmarshal(trimmed, &b) == nil {
		return b
	}
	return false
}

func (s *atifV2StreamState) processEntry(entry *rawEntry) error {
	entryType := strings.TrimSpace(string(entry.Type))
	if entryType == "model_change" {
		if m := resolveProviderModel(string(entry.Provider), string(entry.ModelID), ""); m != "" {
			s.currentModel = m
		}
		return nil
	}
	// Deduplicate replayed ATIF entries across distinct files sharing one
	// session_id using the same bounded per-session hash set as pi-1.
	if s.replay != nil {
		if entryID := kit.CapIdentifier(strings.TrimSpace(string(entry.ID)), kit.DefaultMaxIdentifierBytes); entryID != "" {
			dup, capHit := s.replay.checkAndMark(s.sess.SessionID, kit.HashKey16(entryID), s.fileSeq)
			if capHit {
				s.pendingStep = nil
				s.pendingActionIdx = nil
				s.pendingObsCount = 0
				return errReplayCapExceeded
			}
			if dup {
				return nil
			}
		}
	}

	switch entryType {
	case "message":
		var msg rawMessage
		if !kit.DecodeJSONObjectIfObject(entry.Message, &msg) {
			return nil
		}
		return s.processMessage(entry, &msg)

	case "compaction", "branch_summary":
		if err := s.flushPending(); err != nil {
			return err
		}
		summary := strings.TrimSpace(string(entry.Summary))
		if summary == "" {
			summary = "[" + entryType + "]"
		}
		ts := parsePiTimestamp(entry.Timestamp)
		var (
			metrics *atifv2.StepMetrics
			model   *atifv2.ModelMetadata
			source  = "system"
		)
		if kit.HasNonNullJSON(entry.Usage) {
			pu := decodeUsage(entry.Usage, false, s.forceUnverified)
			if pu.hasAnyData {
				rawModel := resolveProviderModel(string(entry.Provider), kit.FirstNonEmpty(string(entry.Model), string(entry.ModelID)), string(entry.ResponseModel))
				if rawModel == "" {
					rawModel = s.currentModel
				}
				mName, modelSource := kit.ResolveModel(rawModel)
				metrics = buildStepMetricsV2(pu, "")
				if modelSource == telemetrycontract.ModelSourceEvent {
					mn := mName
					model = &atifv2.ModelMetadata{Name: &mn}
				}
				source = "agent"
			}
		}

		textPart := makeTextPartV2(summary)
		var compaction *atifv2.CompactionInfo
		if entryType == "compaction" {
			summaryCopy := *textPart.Text
			compaction = &atifv2.CompactionInfo{
				Summary:      &summaryCopy,
				TokensBefore: kit.NonNegPtr(entry.TokensBefore.Val),
			}
		}

		step := &atifv2.Step{
			StepID:     s.em.Sessions().NextStepID(s.sess.SessionID),
			Source:     source,
			StartTime:  kit.OptStrPtr(ts),
			Model:      model,
			Compaction: compaction,
			Content:    []atifv2.ContentPart{textPart},
			Metrics:    metrics,
		}
		return s.em.EmitStepV2(s.sess.SessionID, s.sess.SessionID, step)

	case "custom_message":
		if err := s.flushPending(); err != nil {
			return err
		}
		text, _, _ := extractContent(entry.Content)
		if text == "" {
			return nil
		}
		ts := parsePiTimestamp(entry.Timestamp)
		step := &atifv2.Step{
			StepID:    s.em.Sessions().NextStepID(s.sess.SessionID),
			Source:    "system",
			StartTime: kit.OptStrPtr(ts),
			Content:   []atifv2.ContentPart{makeTextPartV2(text)},
		}
		return s.em.EmitStepV2(s.sess.SessionID, s.sess.SessionID, step)
	}
	return nil
}

func (s *atifV2StreamState) processMessage(entry *rawEntry, msg *rawMessage) error {
	role := strings.TrimSpace(string(msg.Role))
	ts := resolveEntryTimestamp(entry.Timestamp, msg.Timestamp)

	switch role {
	case "user":
		if err := s.flushPending(); err != nil {
			return err
		}
		text, _, _ := extractContent(msg.Content)
		step := &atifv2.Step{
			StepID:    s.em.Sessions().NextStepID(s.sess.SessionID),
			Source:    "user",
			StartTime: kit.OptStrPtr(ts),
			Content:   []atifv2.ContentPart{makeTextPartV2(text)},
		}
		return s.em.EmitStepV2(s.sess.SessionID, s.sess.SessionID, step)

	case "system", "developer":
		if err := s.flushPending(); err != nil {
			return err
		}
		text, _, _ := extractContent(msg.Content)
		if text == "" {
			return nil
		}
		step := &atifv2.Step{
			StepID:    s.em.Sessions().NextStepID(s.sess.SessionID),
			Source:    "system",
			StartTime: kit.OptStrPtr(ts),
			Content:   []atifv2.ContentPart{makeTextPartV2(text)},
		}
		return s.em.EmitStepV2(s.sess.SessionID, s.sess.SessionID, step)

	case "assistant":
		stopReason := strings.TrimSpace(string(msg.StopReason))
		if stopReason == "pending" || stopReason == "deferred" {
			return nil
		}
		if err := s.flushPending(); err != nil {
			return err
		}

		isError := stopReason == "error" || stopReason == "aborted"
		text, thinking, toolCalls := extractContent(msg.Content)

		var stepErr *atifv2.ErrorInfo
		if isError {
			rawErr := strings.TrimSpace(string(msg.ErrorMessage))
			if rawErr != "" {
				errMsg, _ := kit.TruncateText(rawErr, maxErrorInfoBytesV2)
				stepErr = &atifv2.ErrorInfo{Message: &errMsg}
			}
			if text == "" && len(toolCalls) == 0 {
				if rawErr != "" {
					text = "[error] " + rawErr
				} else if stopReason != "" {
					text = "[" + stopReason + "]"
				}
			}
		}

		rawModel := resolveProviderModel(string(msg.Provider), string(msg.Model), string(msg.ResponseModel))
		if rawModel == "" {
			rawModel = s.currentModel
		}
		mName, modelSource := kit.ResolveModel(rawModel)
		var model *atifv2.ModelMetadata
		if modelSource == telemetrycontract.ModelSourceEvent {
			mn := mName
			model = &atifv2.ModelMetadata{Name: &mn}
		}

		var metrics *atifv2.StepMetrics
		if kit.HasNonNullJSON(msg.Usage) {
			pu := decodeUsage(msg.Usage, isError, s.forceUnverified)
			if pu.hasAnyData {
				metrics = buildStepMetricsV2(pu, strings.TrimSpace(string(msg.ResponseID)))
			}
		}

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

		step := &atifv2.Step{
			StepID:     s.em.Sessions().NextStepID(s.sess.SessionID),
			Source:     "agent",
			StartTime:  kit.OptStrPtr(ts),
			Model:      model,
			Content:    content,
			Actions:    actions,
			Error:      stepErr,
			StopReason: kit.OptStrPtr(stopReason),
			Metrics:    metrics,
		}

		if len(actions) > 0 {
			s.pendingStep = step
			s.pendingActionIdx = make(map[string]int, len(actions))
			for idx, a := range actions {
				if _, exists := s.pendingActionIdx[a.ActionID]; !exists {
					s.pendingActionIdx[a.ActionID] = idx
				}
			}
			s.pendingObsCount = 0
			return nil
		}
		return s.em.EmitStepV2(s.sess.SessionID, s.sess.SessionID, step)

	case "toolResult":
		text, _, _ := extractContent(msg.Content)
		callID := kit.CapIdentifier(strings.TrimSpace(string(msg.ToolCallID)), kit.DefaultMaxIdentifierBytes)
		isErr := parseFlexBool(msg.IsError)

		if s.pendingStep != nil {
			if idx, matched := s.pendingActionIdx[callID]; matched && callID != "" && s.pendingObsCount < maxPendingObservations {
				act := &s.pendingStep.Actions[idx]
				if text != "" {
					act.Output = append(act.Output, makeOutputTextPartV2(text))
				}
				if ts != "" {
					tsCopy := ts
					act.EndTime = &tsCopy
					s.pendingStep.EndTime = &tsCopy
				}
				if isErr {
					errored := true
					act.Errored = &errored
					if errMsg, _ := kit.TruncateText(strings.TrimSpace(text), maxErrorInfoBytesV2); errMsg != "" {
						act.Error = &atifv2.ErrorInfo{Message: &errMsg}
					}
				}
				s.pendingObsCount++
				return nil
			}
			if err := s.flushPending(); err != nil {
				return err
			}
		}

		if text == "" {
			return nil
		}
		step := &atifv2.Step{
			StepID:    s.em.Sessions().NextStepID(s.sess.SessionID),
			Source:    "system",
			StartTime: kit.OptStrPtr(ts),
			Content:   []atifv2.ContentPart{makeTextPartV2(text)},
		}
		return s.em.EmitStepV2(s.sess.SessionID, s.sess.SessionID, step)
	}
	return nil
}

func buildStepMetricsV2(pu parsedUsage, responseID string) *atifv2.StepMetrics {
	if !pu.hasAnyData || pu.overflowed {
		return nil
	}
	m := &atifv2.StepMetrics{
		InputTokens:      pu.contextInput,
		OutputTokens:     pu.output,
		CacheReadTokens:  pu.cacheRead,
		CacheWriteTokens: pu.cacheWrite,
		ReasoningTokens:  pu.reasoning,
		CostUSD:          pu.costUSD,
	}
	// Preserve ATIF v2.0 inclusive invariant: output_tokens >= reasoning_tokens.
	if m.ReasoningTokens != nil && (m.OutputTokens == nil || *m.OutputTokens < *m.ReasoningTokens) {
		out := *m.ReasoningTokens
		m.OutputTokens = &out
	}
	if respID := kit.CapIdentifier(strings.TrimSpace(responseID), kit.DefaultMaxIdentifierBytes); respID != "" {
		m.ResponseID = &respID
	}
	return m
}
