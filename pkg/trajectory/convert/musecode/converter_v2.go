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

package musecode

import (
	"context"
	"fmt"
	"math"
	"path"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv2 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v2"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit"
)

// ParserVersionV2 is the ATIF-v2.0 converter parser version for Muse Code.
const ParserVersionV2 = "muse-code-2"

// ConverterV2 implements convert.Converter for Muse Code transcripts emitting
// Track 2 L1 usage_records (byte-identical to muse-code-1) and native ATIF-v2.0
// steps and session metadata (interface_version 2).
type ConverterV2 struct{}

// NewV2 returns a new ATIF-v2.0 Muse Code trajectory converter.
func NewV2() *ConverterV2 {
	return &ConverterV2{}
}

func init() {
	convert.Register(NewV2())
}

// Harness returns "muse-code".
func (*ConverterV2) Harness() string { return HarnessName }

// ParserVersion returns "muse-code-2".
func (*ConverterV2) ParserVersion() string { return ParserVersionV2 }

// ATIFSchemaVersion implements convert.Converter.
func (*ConverterV2) ATIFSchemaVersion() string { return telemetrycontract.ATIFSchemaVersionV20 }

// Convert transforms Muse Code session.jsonl files into Track 2 L1
// usage_record, atif_v2_step, and v2 session_meta records, sharing native JSONL
// parsing and offset handling with muse-code-1.
func (c *ConverterV2) Convert(ctx context.Context, in convert.Input, emit func(convert.Record) error) error {
	if emit == nil {
		return fmt.Errorf("muse-code-2 converter: emit callback is nil")
	}
	explicitVer := normalizeMuseVersion(strings.TrimSpace(in.HarnessVersion))
	sessions := kit.NewSessionTracker(0, explicitVer)
	emV2, err := kit.NewEmitterV2(kit.Config{
		Harness:       HarnessName,
		ParserVersion: ParserVersionV2,
		AgentName:     HarnessName,
		WorkDir:       in.WorkDir,
		Sessions:      sessions,
	}, emit)
	if err != nil {
		return err
	}

	rs := &runState{
		emV2:              emV2,
		explicitVersion:   explicitVer,
		seenEnvelopeIDs:   kit.NewBoundedSet(maxSeenEnvelopeIDs),
		seenRunRecordIDs:  kit.NewBoundedSet(maxSeenEnvelopeIDs),
		systemStepEmitted: make(map[string]bool),
	}

	files := kit.SortFiles(in.Files)
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if f.Reader == nil {
			continue
		}
		if path.Base(f.NativeRelativePath) != "session.jsonl" {
			continue
		}
		if err := rs.convertFile(ctx, f); err != nil {
			return err
		}
	}

	return emV2.EmitAllSessionMetaV2(explicitVer, nil)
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

func (fs *fileState) emitSimpleStepV2(sess *kit.Session, source, message, ts, modelName string) error {
	var model *atifv2.ModelMetadata
	if modelName != "" {
		mn := modelName
		model = &atifv2.ModelMetadata{Name: &mn}
	}
	step := &atifv2.Step{
		StepID:    fs.rs.sessions().NextStepID(sess.SessionID),
		Source:    source,
		StartTime: kit.OptStrPtr(ts),
		Model:     model,
		Content:   []atifv2.ContentPart{atifv2.TextPart(message)},
	}
	return fs.rs.emV2.EmitStepV2(sess.SessionID, sess.SessionID, step)
}

func (fs *fileState) emitCompactionStepV2(sess *kit.Session, ts string) error {
	summary := "Context compacted"
	step := &atifv2.Step{
		StepID:    fs.rs.sessions().NextStepID(sess.SessionID),
		Source:    "system",
		StartTime: kit.OptStrPtr(ts),
		Compaction: &atifv2.CompactionInfo{
			Summary: &summary,
		},
		Content: []atifv2.ContentPart{atifv2.TextPart(summary)},
	}
	return fs.rs.emV2.EmitStepV2(sess.SessionID, sess.SessionID, step)
}

func (fs *fileState) emitAutomatedReviewStepV2(sess *kit.Session, ts, modelName, msgText string, metrics *atifv2.StepMetrics) error {
	var model *atifv2.ModelMetadata
	if modelName != "" {
		mn := modelName
		model = &atifv2.ModelMetadata{Name: &mn}
	}
	step := &atifv2.Step{
		StepID:    fs.rs.sessions().NextStepID(sess.SessionID),
		Source:    "agent",
		StartTime: kit.OptStrPtr(ts),
		Model:     model,
		Content:   []atifv2.ContentPart{truncatedTextPartV2(msgText, maxStepTextBytes)},
		Metrics:   metrics,
	}
	return fs.rs.emV2.EmitStepV2(sess.SessionID, sess.SessionID, step)
}

func (fs *fileState) emitOrphanToolResultV2(sess *kit.Session, ts, text string) error {
	step := &atifv2.Step{
		StepID:    fs.rs.sessions().NextStepID(sess.SessionID),
		Source:    "agent",
		StartTime: kit.OptStrPtr(ts),
		Content:   []atifv2.ContentPart{atifv2.TextPart(text)},
	}
	return fs.rs.emV2.EmitStepV2(sess.SessionID, sess.SessionID, step)
}

func (fs *fileState) emitPendingStepV2(ps *pendingStep) error {
	var content []atifv2.ContentPart
	if reasText := strings.TrimSpace(ps.reasoning.String()); reasText != "" {
		r := reasText
		content = append(content, atifv2.ReasoningPart(atifv2.ReasoningContent{Text: &r}))
	}

	msgText := strings.TrimSpace(ps.message.String())
	if msgText != "" || (len(content) == 0 && len(ps.toolCalls) == 0) {
		content = append(content, atifv2.TextPart(msgText))
	}

	var actions []atifv2.Action
	if len(ps.toolCalls) > 0 {
		actions = make([]atifv2.Action, 0, len(ps.toolCalls))
		execEnv := "environment"
		for _, tc := range ps.toolCalls {
			actID := fs.rs.uniqueActionID(ps.sessionID, tc.ToolCallID)
			content = append(content, atifv2.ActionPart(actID))
			act := atifv2.Action{
				ActionID:  actID,
				Name:      tc.FunctionName,
				Executor:  &execEnv,
				Arguments: tc.Arguments,
			}
			if idx, ok := ps.obsByCallID[tc.ToolCallID]; ok && idx < len(ps.observations) {
				obs := ps.observations[idx]
				if obs.Content != nil && !obs.Content.IsParts && obs.Content.Text != "" {
					act.Output = []atifv2.OutputContentPart{atifv2.OutputTextPart(obs.Content.Text)}
				}
			}
			if endTS := ps.obsTimestamps[tc.ToolCallID]; endTS != "" {
				tsCopy := endTS
				act.EndTime = &tsCopy
			}
			actions = append(actions, act)
		}
	}

	var model *atifv2.ModelMetadata
	if ps.modelName != "" {
		mn := ps.modelName
		model = &atifv2.ModelMetadata{Name: &mn}
	}

	metrics := ps.metricsV2
	if durMS := computeDurationMS(ps.timestamp, ps.endTimestamp); durMS != nil {
		if metrics == nil {
			metrics = &atifv2.StepMetrics{}
		}
		metrics.DurationMS = durMS
	}

	step := &atifv2.Step{
		StepID:    fs.rs.sessions().NextStepID(ps.sessionID),
		Source:    "agent",
		StartTime: kit.OptStrPtr(ps.timestamp),
		EndTime:   kit.OptStrPtr(ps.endTimestamp),
		Model:     model,
		Content:   content,
		Actions:   actions,
		Metrics:   metrics,
	}
	return fs.rs.emV2.EmitStepV2(ps.sessionID, ps.sessionID, step)
}

func computeDurationMS(startTS, endTS string) *float64 {
	if startTS == "" || endTS == "" {
		return nil
	}
	st, err1 := time.Parse(time.RFC3339Nano, startTS)
	et, err2 := time.Parse(time.RFC3339Nano, endTS)
	if err1 != nil || err2 != nil || et.Before(st) {
		return nil
	}
	dur := float64(et.Sub(st)) / float64(time.Millisecond)
	if math.IsNaN(dur) || math.IsInf(dur, 0) || dur < 0 {
		return nil
	}
	return &dur
}

func buildATIFMetricsV2(rec *telemetrycontract.UsageRecordInput, costUSD *float64) *atifv2.StepMetrics {
	if rec == nil {
		return nil
	}
	m := &atifv2.StepMetrics{}
	var hasAny bool

	if rec.Input != nil || rec.CacheRead != nil || rec.CacheWrite != nil {
		var total int64
		overflow := false
		for _, p := range []*int64{rec.Input, rec.CacheRead, rec.CacheWrite} {
			if p == nil {
				continue
			}
			if total > math.MaxInt64-*p {
				overflow = true
				break
			}
			total += *p
		}
		if !overflow {
			m.InputTokens = &total
			hasAny = true
		}
	}
	if rec.Output != nil {
		out := *rec.Output
		if rec.Reasoning != nil && out < *rec.Reasoning {
			out = *rec.Reasoning
		}
		m.OutputTokens = &out
		hasAny = true
	} else if rec.Reasoning != nil {
		out := *rec.Reasoning
		m.OutputTokens = &out
		hasAny = true
	}
	if rec.CacheRead != nil {
		cr := *rec.CacheRead
		m.CacheReadTokens = &cr
		hasAny = true
	}
	if rec.CacheWrite != nil {
		cw := *rec.CacheWrite
		m.CacheWriteTokens = &cw
		hasAny = true
	}
	if rec.Reasoning != nil {
		rt := *rec.Reasoning
		m.ReasoningTokens = &rt
		hasAny = true
	}
	if costUSD != nil && !math.IsNaN(*costUSD) && !math.IsInf(*costUSD, 0) && *costUSD >= 0 {
		v := *costUSD
		m.CostUSD = &v
		hasAny = true
	}
	if !hasAny {
		return nil
	}
	return m
}
