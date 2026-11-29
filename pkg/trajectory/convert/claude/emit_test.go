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
	"encoding/json"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
)

func TestEmitRecord_DegradesInvalidRecordsPreservingMetrics(t *testing.T) {
	sess := &sessionSummary{
		sessionID:          "sess-deg",
		nativeRelativePath: ".claude/projects/-workspace/sess-deg.jsonl",
		agentVersion:       "2.1.296",
	}
	run := &runSharedState{
		stepIDBySession:     map[string]int{},
		lastValidatedStepID: map[string]int{},
		emittedDedupeKeys:   map[[16]byte]struct{}{},
		baseKeyFlags:        map[[16]byte]uint8{},
		sessionOrder:        []string{"sess-deg"},
		sessions:            map[string]*sessionSummary{"sess-deg": sess},
	}
	st := &fileState{
		relPath:    ".claude/projects/-workspace/sess-deg.jsonl",
		sessionID:  "sess-deg",
		run:        run,
		curSession: sess,
	}

	var emitted []convert.Record
	collect := func(r convert.Record) error {
		emitted = append(emitted, r)
		return nil
	}

	// 1. Invalid ATIF step (bad timestamp, disallowed metrics.extra.scion key)
	// must degrade to a valid marker step keeping token metrics and counting
	// in degraded_records.
	inTok := int64(120)
	outTok := int64(30)
	badTS := "not-a-timestamp"
	calls := 1
	badStep := &atifv18.Step{
		StepID:       1,
		Timestamp:    &badTS,
		Source:       "agent",
		Message:      atifv18.TextMessage("original"),
		LLMCallCount: &calls,
		Metrics: &atifv18.Metrics{
			PromptTokens:     &inTok,
			CompletionTokens: &outTok,
			Extra: map[string]any{
				"scion": map[string]any{
					"input":          inTok,
					"output":         outTok,
					"disallowed_key": "boom",
				},
			},
		},
	}
	if err := st.emitRecord(convert.Record{
		Type:      convert.RecordTypeATIFStep,
		SessionID: "sess-deg",
		ATIFStep:  badStep,
	}, collect); err != nil {
		t.Fatalf("emitRecord bad step: %v", err)
	}

	// 2. Invalid usage_record (oversized model, bad dedupe_key prefix, bad
	// token_status) must degrade to a valid usage_record keeping token metrics.
	badUsage := &telemetrycontract.UsageRecordInput{
		SessionID:   "sess-deg",
		DedupeKey:   "badprefix:" + strings.Repeat("x", 2_000_000),
		EventTS:     "2026-11-28T10:00:01Z",
		Model:       strings.Repeat("<", 400_000),
		Status:      telemetrycontract.UsageRecordStatusOK,
		Calls:       0, // invalid (<1)
		Input:       &inTok,
		Output:      &outTok,
		TokenStatus: "invalid_status",
	}
	if err := st.emitRecord(convert.Record{
		Type:  convert.RecordTypeUsage,
		Usage: badUsage,
	}, collect); err != nil {
		t.Fatalf("emitRecord bad usage: %v", err)
	}

	// 3. Emit session_meta and verify degraded_records == 2.
	if err := emitSessionMetaSummary(sess, "", collect); err != nil {
		t.Fatalf("emitSessionMetaSummary: %v", err)
	}

	// 4. Invalid session_meta (oversized stats > 64 KiB and invalid path) must
	// also degrade cleanly.
	badMeta := &convert.SessionMeta{
		SessionID:          strings.Repeat("S", 500_000),
		NativeRelativePath: "invalid/path.txt",
		Agent:              atifv18.Agent{Name: ""},
		Stats: map[string]any{
			"huge": strings.Repeat("Z", 100_000),
		},
	}
	if err := st.emitRecord(convert.Record{
		Type:        convert.RecordTypeSessionMeta,
		SessionMeta: badMeta,
	}, collect); err != nil {
		t.Fatalf("emitRecord bad meta: %v", err)
	}

	if len(emitted) != 4 {
		t.Fatalf("got %d emitted records, want 4", len(emitted))
	}

	// Validate every emitted record against L1 + ATIF schema.
	for i, rec := range emitted {
		line, err := convert.MarshalRecord(rec)
		if err != nil {
			t.Fatalf("rec %d marshal: %v", i, err)
		}
		if err := convert.ValidateRecordLine(rec.Type, line, HarnessName, 0); err != nil {
			t.Fatalf("rec %d (%s) failed ValidateRecordLine: %v\nline: %s", i, rec.Type, err, line)
		}
	}

	// Verify step kept token metrics and has degraded marker.
	degStep := emitted[0].ATIFStep
	if degStep.Metrics == nil || degStep.Metrics.PromptTokens == nil || *degStep.Metrics.PromptTokens != 120 {
		t.Fatalf("degraded step lost prompt_tokens: %+v", degStep.Metrics)
	}
	if degStep.Extra["degraded"] != true {
		t.Fatalf("degraded step missing extra.degraded=true: %+v", degStep.Extra)
	}

	// Verify usage kept token metrics.
	degUsage := emitted[1].Usage
	if degUsage.Input == nil || *degUsage.Input != 120 || degUsage.Output == nil || *degUsage.Output != 30 {
		t.Fatalf("degraded usage lost token metrics: %+v", degUsage)
	}

	// Verify session_meta counted degraded_records == 2.
	metaLine, _ := convert.MarshalRecord(emitted[2])
	var metaObj map[string]any
	_ = json.Unmarshal(metaLine, &metaObj)
	stats, _ := metaObj["stats"].(map[string]any)
	if got, _ := stats["degraded_records"].(float64); got != 2 {
		t.Fatalf("session_meta stats.degraded_records = %v, want 2", stats["degraded_records"])
	}
}

func TestJSONEncodedStringLenMatchesMarshal(t *testing.T) {
	samples := []string{
		"",
		"hello world",
		`<script>&"\"` + "\n\r\t\x00\x01\x08\x0c\x1f",
		"line\u2028sep\u2029para",
		"utf8: 日本語 🚀 café",
		"invalid:\xff\xfe\x80end",
		strings.Repeat("\x01", 1024),
	}
	for _, s := range samples {
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatalf("json.Marshal(%q): %v", s, err)
		}
		got := jsonEncodedStringLen(s)
		if got != len(b) {
			t.Fatalf("jsonEncodedStringLen(%q) = %d, want %d (marshaled=%s)", s, got, len(b), b)
		}
	}
}
