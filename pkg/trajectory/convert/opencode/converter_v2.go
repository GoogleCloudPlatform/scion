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

package opencode

import (
	"context"
	"fmt"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv2 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v2"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit"
)

// ParserVersionV2 is the ATIF-v2.0 converter parser version for OpenCode 2.x.
const ParserVersionV2 = "opencode-2"

// opencodeExtensionNamespace is the reverse-DNS ATIF-v2.0 extension namespace
// for OpenCode-specific step provenance (copied fork context, subagent metadata).
const opencodeExtensionNamespace = "io.scion.opencode"

// ConverterV2 implements convert.Converter for OpenCode 2.x emitting Track 2 L1
// usage_records (byte-identical to opencode-1) and native ATIF-v2.0 steps and
// session metadata (interface_version 2).
type ConverterV2 struct {
	opts Options
}

// NewV2 returns a new ATIF-v2.0 OpenCode converter with default options.
func NewV2() *ConverterV2 {
	return &ConverterV2{}
}

// NewV2WithOptions returns a new ATIF-v2.0 OpenCode converter with custom options.
func NewV2WithOptions(opts Options) *ConverterV2 {
	return &ConverterV2{opts: opts}
}

func init() {
	convert.Register(NewV2())
}

// Harness returns "opencode".
func (*ConverterV2) Harness() string { return HarnessName }

// ParserVersion returns "opencode-2".
func (*ConverterV2) ParserVersion() string { return ParserVersionV2 }

// ATIFSchemaVersion implements convert.Converter.
func (*ConverterV2) ATIFSchemaVersion() string { return telemetrycontract.ATIFSchemaVersionV20 }

// Convert transforms a run's OpenCode 2.x allowlist_copy SQLite snapshots into
// canonical Track 2 L1 usage_record, atif_v2_step, and v2 session_meta records,
// sharing snapshot materialization and native SQLite decoding with opencode-1.
func (c *ConverterV2) Convert(ctx context.Context, in convert.Input, emit func(convert.Record) error) error {
	if emit == nil {
		return fmt.Errorf("opencode-2 converter: emit callback is nil")
	}
	emV2, err := kit.NewEmitterV2(kit.Config{
		Harness:       HarnessName,
		ParserVersion: ParserVersionV2,
		AgentName:     HarnessName,
		WorkDir:       in.WorkDir,
	}, emit)
	if err != nil {
		return err
	}

	sink := &snapshotSink{emV2: emV2}
	agentVersion, err := runConvertSnapshots(ctx, in, c.opts, sink)
	if err != nil {
		return err
	}
	return emV2.EmitAllSessionMetaV2(agentVersion, nil)
}

func truncatedTextPartV2(raw string, limit int) atifv2.ContentPart {
	origBytes := int64(len(raw))
	trimmed, wasTrunc := kit.TruncateText(raw, limit)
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

func truncatedReasoningPartV2(raw string, limit int) atifv2.ContentPart {
	origBytes := int64(len(raw))
	trimmed, wasTrunc := kit.TruncateText(raw, limit)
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

func truncatedOutputTextPartV2(raw string, limit int) atifv2.OutputContentPart {
	origBytes := int64(len(raw))
	trimmed, wasTrunc := kit.TruncateText(raw, limit)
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

func ensureOpenCodeExtV2(step *atifv2.Step) map[string]any {
	if step.Extensions == nil {
		step.Extensions = make(map[string]map[string]any)
	}
	ext := step.Extensions[opencodeExtensionNamespace]
	if ext == nil {
		ext = make(map[string]any)
		step.Extensions[opencodeExtensionNamespace] = ext
	}
	return ext
}

func applyCopiedContextV2(step *atifv2.Step, forkOriginID string, isForkNotice bool) {
	if forkOriginID != "" {
		orig := forkOriginID
		reason := "fork"
		step.OriginalTrajectoryID = &orig
		step.OriginalTrajectoryReason = &reason
	}
	ext := ensureOpenCodeExtV2(step)
	ext["is_copied_context"] = true
	if isForkNotice {
		ext["fork_notice"] = true
	}
}

func emitMessageV2(
	sink *snapshotSink,
	sess *kit.Session,
	msg *messageAccum,
	sessDefaultModel string,
	forceUnverified bool,
	isCopied bool,
	forkOriginID string,
	emittedAny *bool,
) error {
	switch msg.msgType {
	case "idle":
		return nil

	case "user":
		var d userMsgJSON
		_ = kit.DecodeJSONObjectIfObject([]byte(msg.data), &d)
		part := truncatedTextPartV2(string(d.Text), maxFieldTextBytes)
		startTS := firstValidEpochMillis(d.Time.Created.Val, &msg.timeCreated)
		step := &atifv2.Step{
			StepID:    sink.sessions().NextStepID(sess.SessionID),
			Source:    "user",
			StartTime: kit.OptStrPtr(startTS),
			Content:   []atifv2.ContentPart{part},
		}
		if isCopied {
			applyCopiedContextV2(step, forkOriginID, false)
		}
		if emittedAny != nil {
			*emittedAny = true
		}
		if err := sink.emV2.EmitStepV2(sess.SessionID, sess.SessionID, step); err != nil {
			return &fatalEmitError{err: err}
		}
		return nil

	case "synthetic":
		var d syntheticMsgJSON
		_ = kit.DecodeJSONObjectIfObject([]byte(msg.data), &d)
		isForkNotice := msg.msgID == "msg_fork_notice_"+msg.sessionID ||
			strings.EqualFold(strings.TrimSpace(string(d.Description)), "Fork notice")
		rawText := kit.FirstNonEmpty(string(d.Text), string(d.Description))
		part := truncatedTextPartV2(rawText, maxFieldTextBytes)
		startTS := firstValidEpochMillis(d.Time.Created.Val, &msg.timeCreated)
		step := &atifv2.Step{
			StepID:    sink.sessions().NextStepID(sess.SessionID),
			Source:    "system",
			StartTime: kit.OptStrPtr(startTS),
			Content:   []atifv2.ContentPart{part},
		}
		if isForkNotice || isCopied {
			applyCopiedContextV2(step, forkOriginID, isForkNotice)
		}
		if kit.HasNonNullJSON(d.Metadata) {
			var meta syntheticMetaJSON
			if kit.DecodeJSONObjectIfObject(d.Metadata, &meta) && strings.TrimSpace(string(meta.Source)) == "subagent" {
				ext := ensureOpenCodeExtV2(step)
				ext["source"] = "subagent"
				if cid := strings.TrimSpace(string(meta.ChildID)); cid != "" {
					ext["child_session_id"] = sink.sessions().NormalizeID(cid)
				}
				if ag := strings.TrimSpace(string(meta.Agent)); ag != "" {
					ext["agent"] = kit.CapIdentifier(ag, kit.DefaultMaxIdentifierBytes)
				}
				if st := strings.TrimSpace(string(meta.State)); st != "" {
					ext["state"] = kit.CapIdentifier(st, kit.DefaultMaxIdentifierBytes)
				}
			}
		}
		if emittedAny != nil {
			*emittedAny = true
		}
		if err := sink.emV2.EmitStepV2(sess.SessionID, sess.SessionID, step); err != nil {
			return &fatalEmitError{err: err}
		}
		return nil

	case "assistant":
		return emitAssistantMessageV2(sink, sess, msg, sessDefaultModel, forceUnverified, isCopied, forkOriginID, emittedAny)

	default:
		sess.AddStat("unknown_message_types", 1)
		return nil
	}
}

func emitAssistantMessageV2(
	sink *snapshotSink,
	sess *kit.Session,
	msg *messageAccum,
	sessDefaultModel string,
	forceUnverified bool,
	isCopied bool,
	forkOriginID string,
	emittedAny *bool,
) error {
	parsed := parseAssistantEnvelope(sess, msg, sessDefaultModel, forceUnverified, isCopied)
	d := parsed.d

	var (
		textParts      []string
		reasoningParts []string
		actions        []atifv2.Action
	)
	execEnv := "environment"

	for _, p := range msg.parts {
		switch p.partType {
		case "text":
			var pt partTextJSON
			if kit.DecodeJSONObjectIfObject([]byte(p.data), &pt) && string(pt.Text) != "" {
				textParts = append(textParts, string(pt.Text))
			}
		case "reasoning":
			// Only read text; never read native.signature or native.thoughtSignature.
			var pr partTextJSON
			if kit.DecodeJSONObjectIfObject([]byte(p.data), &pr) && string(pr.Text) != "" {
				reasoningParts = append(reasoningParts, string(pr.Text))
			}
		case "tool":
			if len(actions) >= maxObsResultsPerStep {
				continue
			}
			var tp toolPartJSON
			_ = kit.DecodeJSONObjectIfObject([]byte(p.data), &tp)

			baseCallID := kit.CapIdentifier(
				kit.FirstNonEmpty(p.callID, strings.TrimSpace(string(tp.ID)), fmt.Sprintf("%s:p%d", msg.msgID, p.ordinal)),
				kit.DefaultMaxIdentifierBytes,
			)
			callID := sink.uniqueActionID(sess.SessionID, baseCallID)
			fnName := kit.CapIdentifier(
				kit.FirstNonEmpty(strings.TrimSpace(string(tp.Name)), "unknown"),
				kit.DefaultMaxIdentifierBytes,
			)
			args := map[string]any{}
			var st toolStateJSON
			if kit.HasNonNullJSON(tp.State) && kit.DecodeJSONObjectIfObject(tp.State, &st) {
				if kit.HasNonNullJSON(st.Input) {
					var decodedArgs map[string]any
					if kit.DecodeJSONObjectIfObject(st.Input, &decodedArgs) && decodedArgs != nil {
						args = decodedArgs
					}
				}
			}

			act := atifv2.Action{
				ActionID:  callID,
				Name:      fnName,
				Executor:  &execEnv,
				Arguments: args,
			}

			status := strings.TrimSpace(string(st.Status))
			switch status {
			case "completed":
				var entries []toolContentEntryJSON
				if kit.HasNonNullJSON(st.Content) && kit.DecodeJSONArrayIfArray(st.Content, &entries) {
					var pieces []string
					for _, e := range entries {
						if string(e.Text) != "" {
							pieces = append(pieces, string(e.Text))
						}
					}
					if obsContent := strings.Join(pieces, "\n"); obsContent != "" {
						act.Output = []atifv2.OutputContentPart{truncatedOutputTextPartV2(obsContent, maxFieldTextBytes)}
					}
				}
			case "error":
				var te toolErrorJSON
				if kit.HasNonNullJSON(st.Error) {
					_ = kit.DecodeJSONObjectIfObject(st.Error, &te)
				}
				obsContent := kit.FirstNonEmpty(strings.TrimSpace(string(te.Message)), strings.TrimSpace(string(te.Type)), "tool error")
				errored := true
				act.Errored = &errored
				errMsg, _ := kit.TruncateText(obsContent, 512)
				if errMsg != "" {
					act.Error = &atifv2.ErrorInfo{Message: &errMsg}
				}
				if obsContent != "" {
					act.Output = []atifv2.OutputContentPart{truncatedOutputTextPartV2(obsContent, maxFieldTextBytes)}
				}
			}

			if strings.TrimSpace(string(tp.Name)) == "subagent" && kit.HasNonNullJSON(st.Metadata) {
				var tm toolMetadataJSON
				if kit.DecodeJSONObjectIfObject(st.Metadata, &tm) {
					if childSID := strings.TrimSpace(string(tm.SessionID)); childSID != "" {
						canonicalChild := sink.sessions().NormalizeID(childSID)
						act.Canonical = &atifv2.CanonicalAction{
							Type: "subagent",
							Subagent: &atifv2.CanonicalSubagent{
								TrajectoryID: &canonicalChild,
							},
						}
					}
				}
			}

			actions = append(actions, act)
		}
	}

	var content []atifv2.ContentPart
	rawReas := strings.Join(reasoningParts, "\n")
	if rawReas != "" {
		content = append(content, truncatedReasoningPartV2(rawReas, maxFieldTextBytes))
	}

	rawMsg := strings.Join(textParts, "\n")
	if rawMsg == "" && len(actions) == 0 {
		if parsed.isAborted && rawReas == "" {
			rawMsg = "[aborted]"
		} else if parsed.isError {
			rawMsg = parsed.sanitizedErr
		}
	}
	if rawMsg != "" || (len(content) == 0 && len(actions) == 0) {
		content = append(content, truncatedTextPartV2(rawMsg, maxFieldTextBytes))
	}
	for _, act := range actions {
		content = append(content, atifv2.ActionPart(act.ActionID))
	}

	startTS := firstValidEpochMillis(d.Time.Created.Val, &msg.timeCreated)
	endTS := firstValidEpochMillis(d.Time.Completed.Val)

	var durationMS *float64
	var startMS int64
	if d.Time.Created.Val != nil && *d.Time.Created.Val > 0 && *d.Time.Created.Val <= maxValidEpochMillis {
		startMS = *d.Time.Created.Val
	} else if msg.timeCreated > 0 && msg.timeCreated <= maxValidEpochMillis {
		startMS = msg.timeCreated
	}
	if startMS > 0 && d.Time.Completed.Val != nil && *d.Time.Completed.Val >= startMS && *d.Time.Completed.Val <= maxValidEpochMillis {
		dur := float64(*d.Time.Completed.Val - startMS)
		durationMS = &dur
	}

	var model *atifv2.ModelMetadata
	if parsed.modelSource != telemetrycontract.ModelSourceUnknown {
		mn := parsed.model
		model = &atifv2.ModelMetadata{Name: &mn}
	}

	var stepErr *atifv2.ErrorInfo
	if parsed.isError && parsed.sanitizedErr != "" {
		errMsg := parsed.sanitizedErr
		stepErr = &atifv2.ErrorInfo{Message: &errMsg}
	}

	var stopReason *string
	if parsed.finish != "" {
		sr := kit.CapIdentifier(parsed.finish, kit.DefaultMaxIdentifierBytes)
		stopReason = &sr
	}

	var metrics *atifv2.StepMetrics
	if !isCopied && (!parsed.unknownUsage || parsed.hasPositiveCost || durationMS != nil) {
		m := &atifv2.StepMetrics{
			DurationMS: durationMS,
		}
		if !parsed.unknownUsage || parsed.hasPositiveCost {
			m.InputTokens = parsed.contextInput
			m.CacheReadTokens = parsed.cacheRead
			m.CacheWriteTokens = parsed.cacheWrite
			m.ReasoningTokens = parsed.reasTok
			if parsed.outTok != nil {
				out := *parsed.outTok
				if parsed.reasTok != nil && out < *parsed.reasTok {
					out = *parsed.reasTok
				}
				m.OutputTokens = &out
			} else if parsed.reasTok != nil {
				out := *parsed.reasTok
				m.OutputTokens = &out
			}
			if parsed.hasPositiveCost {
				cVal := *parsed.cost
				m.CostUSD = &cVal
			}
		}
		metrics = m
	}

	step := &atifv2.Step{
		StepID:     sink.sessions().NextStepID(sess.SessionID),
		Source:     "agent",
		StartTime:  kit.OptStrPtr(startTS),
		EndTime:    kit.OptStrPtr(endTS),
		Model:      model,
		Content:    content,
		Actions:    actions,
		Error:      stepErr,
		StopReason: stopReason,
		Metrics:    metrics,
	}
	if isCopied {
		applyCopiedContextV2(step, forkOriginID, false)
	}

	if emittedAny != nil {
		*emittedAny = true
	}
	if err := sink.emV2.EmitStepV2(sess.SessionID, sess.SessionID, step); err != nil {
		return &fatalEmitError{err: err}
	}

	return emitAssistantUsage(sink, sess, &parsed)
}
