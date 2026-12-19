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

package geminicli

import (
	"context"
	"errors"
	"math"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv2 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v2"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit"
)

// ParserVersionV2 is the ATIF-v2.0 converter parser version for Gemini CLI.
const ParserVersionV2 = "gemini-cli-2"

// ConverterV2 converts Gemini CLI JSONL transcripts into Track 2 L1
// usage_records (byte-identical to gemini-cli-1) and native ATIF-v2.0 steps and
// session metadata (interface_version 2).
type ConverterV2 struct{}

// NewV2 returns a new ATIF-v2.0 Gemini CLI converter.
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

func (fs *fileState) sessions() *kit.SessionTracker {
	if fs.emV2 != nil {
		return fs.emV2.Sessions()
	}
	return fs.em.Sessions()
}

func (fs *fileState) emitUsage(rec telemetrycontract.UsageRecordInput) error {
	if fs.emV2 != nil {
		return fs.emV2.EmitUsage(rec)
	}
	return fs.em.EmitUsage(rec)
}

// Convert streams usage_record, atif_v2_step, and v2 session_meta records for
// all Gemini CLI JSONL files in in.Files in deterministic order, sharing the
// native transcript parser core with gemini-cli-1.
func (c *ConverterV2) Convert(ctx context.Context, in convert.Input, emit func(convert.Record) error) error {
	if emit == nil {
		return errors.New("geminicli-2.Convert: nil emit callback")
	}
	harnessVer := kit.CapIdentifier(strings.TrimSpace(in.HarnessVersion), kit.DefaultMaxIdentifierBytes)
	emV2, err := kit.NewEmitterV2(kit.Config{
		Harness:       HarnessName,
		ParserVersion: ParserVersionV2,
		AgentName:     AgentName,
		WorkDir:       in.WorkDir,
		Sessions:      kit.NewSessionTracker(0, harnessVer),
	}, emit)
	if err != nil {
		return err
	}

	emittedSteps := make(map[string]*kit.BoundedSet)
	v1Core := &Converter{}
	files := kit.SortFiles(in.Files)

	for _, file := range files {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if file.Reader == nil {
			continue
		}
		if err := v1Core.convertFile(ctx, nil, emV2, file, harnessVer, emittedSteps); err != nil {
			return err
		}
	}

	fallbackVer := harnessVer
	if fallbackVer == "" {
		fallbackVer = "unknown"
	}
	return emV2.EmitAllSessionMetaV2(fallbackVer, defaultSessionStatKeys)
}

func (fs *fileState) emitUserStepV2(sid string, m *geminiMessage) error {
	step := &atifv2.Step{
		StepID:    fs.sessions().NextStepID(sid),
		Source:    "user",
		StartTime: kit.OptStrPtr(m.Timestamp),
		Content:   []atifv2.ContentPart{atifv2.TextPart(m.Text)},
	}
	return fs.emV2.EmitStepV2(sid, sid, step)
}

func (fs *fileState) emitSystemStepV2(sid string, m *geminiMessage) error {
	step := &atifv2.Step{
		StepID:    fs.sessions().NextStepID(sid),
		Source:    "system",
		StartTime: kit.OptStrPtr(m.Timestamp),
		Content:   []atifv2.ContentPart{atifv2.TextPart(m.Text)},
	}
	return fs.emV2.EmitStepV2(sid, sid, step)
}

func (fs *fileState) emitCompactionStepV2(sid string, m *geminiMessage) error {
	summary := m.Text
	comp := &atifv2.CompactionInfo{}
	if summary != "" {
		s := summary
		comp.Summary = &s
	}
	step := &atifv2.Step{
		StepID:     fs.sessions().NextStepID(sid),
		Source:     "system",
		StartTime:  kit.OptStrPtr(m.Timestamp),
		Compaction: comp,
		Content:    []atifv2.ContentPart{atifv2.TextPart(summary)},
	}
	return fs.emV2.EmitStepV2(sid, sid, step)
}

func (fs *fileState) emitGeminiStepV2(sid string, m *geminiMessage, usageRec *telemetrycontract.UsageRecordInput) error {
	var content []atifv2.ContentPart
	if m.Reasoning != "" {
		r := m.Reasoning
		content = append(content, atifv2.ReasoningPart(atifv2.ReasoningContent{Text: &r}))
	}
	if m.Text != "" || (len(content) == 0 && len(m.ToolCalls) == 0) {
		content = append(content, atifv2.TextPart(m.Text))
	}

	var actions []atifv2.Action
	endTime := m.Timestamp
	if len(m.ToolCalls) > 0 {
		actions = make([]atifv2.Action, 0, len(m.ToolCalls))
		execEnv := "environment"
		for _, tc := range m.ToolCalls {
			args := tc.Args
			if args == nil {
				args = map[string]any{}
			}
			act := atifv2.Action{
				ActionID:  tc.ID,
				Name:      tc.Name,
				Executor:  &execEnv,
				Arguments: args,
				StartTime: kit.OptStrPtr(tc.Timestamp),
			}
			if tc.Timestamp != "" {
				endTime = tc.Timestamp
			}
			if tc.HasRes && tc.Result != "" {
				act.Output = []atifv2.OutputContentPart{atifv2.OutputTextPart(tc.Result)}
			}
			if isToolErrorStatus(tc.Status) {
				errored := true
				act.Errored = &errored
				rawErr := tc.Result
				if rawErr == "" {
					rawErr = tc.Status
				}
				if errMsg, _ := kit.TruncateText(rawErr, 512); errMsg != "" {
					act.Error = &atifv2.ErrorInfo{Message: &errMsg}
				}
			}
			content = append(content, atifv2.ActionPart(act.ActionID))
			actions = append(actions, act)
		}
	}

	var model *atifv2.ModelMetadata
	if m.Model != "" {
		mn := m.Model
		model = &atifv2.ModelMetadata{Name: &mn}
	}

	var metrics *atifv2.StepMetrics
	if usageRec != nil && usageRec.TokenStatus != telemetrycontract.TokenStatusMalformed {
		metrics = buildATIFV2Metrics(usageRec)
	}

	step := &atifv2.Step{
		StepID:    fs.sessions().NextStepID(sid),
		Source:    "agent",
		StartTime: kit.OptStrPtr(m.Timestamp),
		EndTime:   kit.OptStrPtr(endTime),
		Model:     model,
		Content:   content,
		Actions:   actions,
		Metrics:   metrics,
	}
	return fs.emV2.EmitStepV2(sid, sid, step)
}

func buildATIFV2Metrics(rec *telemetrycontract.UsageRecordInput) *atifv2.StepMetrics {
	if rec == nil {
		return nil
	}
	hasInput := rec.Input != nil || rec.CacheRead != nil
	hasOutput := rec.Output != nil
	hasCacheRead := rec.CacheRead != nil
	hasReasoning := rec.Reasoning != nil
	hasCost := rec.ReportedCostMicros != nil
	if !hasInput && !hasOutput && !hasCacheRead && !hasReasoning && !hasCost {
		return nil
	}

	m := &atifv2.StepMetrics{}
	if hasInput {
		inVal := kit.PtrVal(rec.Input)
		crVal := kit.PtrVal(rec.CacheRead)
		if crVal <= math.MaxInt64-inVal {
			inclusive := inVal + crVal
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
	if hasReasoning {
		r := *rec.Reasoning
		m.ReasoningTokens = &r
	}
	if hasCost {
		c := float64(*rec.ReportedCostMicros) / 1e6
		m.CostUSD = &c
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
