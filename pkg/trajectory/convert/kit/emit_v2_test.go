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
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv2 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v2"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
)

func TestEmitterV2_OversizedStepTruncationAndModifiedFields(t *testing.T) {
	var emitted []convert.Record
	em, err := NewEmitterV2(Config{
		Harness:       "claude",
		ParserVersion: "claude-2",
		AgentName:     "claude-code",
		MaxLineBytes:  32 << 10, // 32 KiB test cap to exercise progressive truncation quickly
	}, func(rec convert.Record) error {
		emitted = append(emitted, rec)
		return nil
	})
	if err != nil {
		t.Fatalf("NewEmitterV2: %v", err)
	}

	sess := em.Sessions().Ensure("sess-1", ".claude/projects/-workspace/sess-1.jsonl", false, "", "")
	inTok := int64(1000)
	outTok := int64(250)
	cacheRead := int64(400)
	cacheWrite := int64(100)
	bigText := strings.Repeat("A", 40<<10)
	bigArg := strings.Repeat("B", 10<<10)
	bigOut := strings.Repeat("C", 40<<10)

	step := &atifv2.Step{
		StepID: 1,
		Source: "agent",
		Content: []atifv2.ContentPart{
			atifv2.TextPart(bigText),
			atifv2.ActionPart("call-1"),
		},
		Actions: []atifv2.Action{
			{
				ActionID:  "call-1",
				Name:      "Bash",
				Arguments: map[string]any{"command": bigArg},
				Output:    []atifv2.OutputContentPart{atifv2.OutputTextPart(bigOut)},
			},
		},
		Metrics: &atifv2.StepMetrics{
			InputTokens:      &inTok,
			OutputTokens:     &outTok,
			CacheReadTokens:  &cacheRead,
			CacheWriteTokens: &cacheWrite,
		},
	}

	if err := em.EmitStepV2(sess.SessionID, sess.SessionID, step); err != nil {
		t.Fatalf("EmitStepV2: %v", err)
	}
	if err := em.EmitAllSessionMetaV2("2.1.0", nil); err != nil {
		t.Fatalf("EmitAllSessionMetaV2: %v", err)
	}

	if len(emitted) != 2 {
		t.Fatalf("expected 2 emitted records (step + meta), got %d", len(emitted))
	}
	stepRec := emitted[0]
	if stepRec.Type != convert.RecordTypeATIFV2Step || stepRec.ATIFV2Step == nil {
		t.Fatalf("unexpected first record: %+v", stepRec)
	}
	line, err := convert.MarshalRecord(stepRec)
	if err != nil {
		t.Fatalf("MarshalRecord: %v", err)
	}
	if len(line) > 32<<10 {
		t.Fatalf("encoded line %d bytes exceeds 32 KiB cap", len(line))
	}
	if err := convert.ValidateRecordLineV2(convert.RecordTypeATIFV2Step, line, "claude", 0); err != nil {
		t.Fatalf("ValidateRecordLineV2: %v", err)
	}

	got := stepRec.ATIFV2Step
	// Metrics must be preserved intact.
	if got.Metrics == nil || got.Metrics.InputTokens == nil || *got.Metrics.InputTokens != 1000 || *got.Metrics.CacheWriteTokens != 100 {
		t.Fatalf("metrics were not preserved: %+v", got.Metrics)
	}
	// modified_fields must record truncation on truncated content/action fields.
	hasModified := len(got.ModifiedFields) > 0
	for _, p := range got.Content {
		if len(p.ModifiedFields) > 0 {
			hasModified = true
		}
	}
	for _, a := range got.Actions {
		if len(a.ModifiedFields) > 0 {
			hasModified = true
		}
		for _, o := range a.Output {
			if len(o.ModifiedFields) > 0 {
				hasModified = true
			}
		}
	}
	if !hasModified {
		t.Fatal("expected modified_fields to record truncation on oversized step")
	}
}

func TestEmitterV2_SequentialStepIDPerTrajectoryAndDegrade(t *testing.T) {
	var emitted []convert.Record
	em, err := NewEmitterV2(Config{
		Harness:       "claude",
		ParserVersion: "claude-2",
		AgentName:     "claude-code",
	}, func(rec convert.Record) error {
		emitted = append(emitted, rec)
		return nil
	})
	if err != nil {
		t.Fatalf("NewEmitterV2: %v", err)
	}

	sess := em.Sessions().Ensure("sess-seq", ".claude/projects/-workspace/sess-seq.jsonl", false, "", "")
	// Emit step with invalid source & wrong step_id on traj-a -> must degrade, preserve metrics, increment degraded_records.
	inTok := int64(50)
	outTok := int64(10)
	badStep := &atifv2.Step{
		StepID:  99,
		Source:  "invalid_source",
		Content: []atifv2.ContentPart{atifv2.TextPart("bad")},
		Metrics: &atifv2.StepMetrics{
			InputTokens:  &inTok,
			OutputTokens: &outTok,
		},
	}
	if err := em.EmitStepV2(sess.SessionID, "traj-a", badStep); err != nil {
		t.Fatalf("EmitStepV2(traj-a): %v", err)
	}
	// Separate trajectory_id under the same session starts at step_id 1 independently.
	goodStep := &atifv2.Step{
		StepID:  1,
		Source:  "user",
		Content: []atifv2.ContentPart{atifv2.TextPart("hello")},
	}
	if err := em.EmitStepV2(sess.SessionID, "traj-b", goodStep); err != nil {
		t.Fatalf("EmitStepV2(traj-b): %v", err)
	}
	if err := em.EmitAllSessionMetaV2("2.1.0", nil); err != nil {
		t.Fatalf("EmitAllSessionMetaV2: %v", err)
	}

	if len(emitted) != 3 {
		t.Fatalf("expected 3 records, got %d", len(emitted))
	}
	if emitted[0].ATIFV2Step.StepID != 1 || emitted[0].TrajectoryID != "traj-a" {
		t.Fatalf("traj-a step_id=%d, want 1", emitted[0].ATIFV2Step.StepID)
	}
	if emitted[0].ATIFV2Step.Metrics == nil || *emitted[0].ATIFV2Step.Metrics.InputTokens != 50 {
		t.Fatalf("degraded step lost metrics: %+v", emitted[0].ATIFV2Step.Metrics)
	}
	if emitted[1].ATIFV2Step.StepID != 1 || emitted[1].TrajectoryID != "traj-b" {
		t.Fatalf("traj-b step_id=%d, want 1", emitted[1].ATIFV2Step.StepID)
	}
	meta := emitted[2].SessionMetaV2
	if meta == nil || meta.Stats["degraded_records"] != 1 {
		t.Fatalf("expected degraded_records=1 in session_meta stats, got %+v", meta)
	}
}

func TestEmitterV2_SharesUsageDedupe(t *testing.T) {
	var emitted []convert.Record
	em, err := NewEmitterV2(Config{
		Harness:       "claude",
		ParserVersion: "claude-2",
		AgentName:     "claude-code",
	}, func(rec convert.Record) error {
		emitted = append(emitted, rec)
		return nil
	})
	if err != nil {
		t.Fatalf("NewEmitterV2: %v", err)
	}
	sess := em.Sessions().Ensure("sess-u", ".claude/projects/-workspace/sess-u.jsonl", false, "", "")
	inTok := int64(10)
	outTok := int64(5)
	u := telemetrycontract.UsageRecordInput{
		SessionID:       sess.SessionID,
		DedupeKey:       "claude:req-1",
		EventTS:         "2026-04-17T00:00:00Z",
		Model:           "claude-sonnet-4-6",
		ModelSource:     telemetrycontract.ModelSourceEvent,
		Status:          telemetrycontract.UsageRecordStatusOK,
		Calls:           1,
		Input:           &inTok,
		Output:          &outTok,
		InputDerivation: telemetrycontract.InputDerivationReported,
		TokenStatus:     telemetrycontract.TokenStatusReported,
	}
	if err := em.EmitUsage(u); err != nil {
		t.Fatalf("first EmitUsage: %v", err)
	}
	if err := em.EmitUsage(u); err != nil {
		t.Fatalf("duplicate EmitUsage: %v", err)
	}
	if len(emitted) != 1 {
		t.Fatalf("expected 1 usage_record after dedupe, got %d", len(emitted))
	}
}
