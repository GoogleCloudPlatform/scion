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

package kit_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit"
)

func TestCapIdentifierAndSessionID(t *testing.T) {
	short := "sess-123"
	if got := kit.CapIdentifier(short, 256); got != short {
		t.Fatalf("short identifier modified: %q", got)
	}
	exact := strings.Repeat("a", 256)
	if got := kit.CapSessionID(exact); got != exact {
		t.Fatalf("exact 256-byte session_id modified: len=%d", len(got))
	}
	over := strings.Repeat("a", 257)
	capped1 := kit.CapSessionID(over)
	capped2 := kit.CapSessionID(over)
	if capped1 != capped2 {
		t.Fatalf("CapSessionID not deterministic: %q vs %q", capped1, capped2)
	}
	if !strings.HasPrefix(capped1, "h:") || len(capped1) != 34 {
		t.Fatalf("CapSessionID format = %q (len=%d), want h:<32-hex>", capped1, len(capped1))
	}
	other := strings.Repeat("b", 257)
	if kit.CapSessionID(other) == capped1 {
		t.Fatalf("distinct oversized identifiers collided")
	}
}

func TestDedupeKeyInjectivityAndGuard(t *testing.T) {
	// Ensure ":" and "%" in components cannot collide across fields.
	k1 := kit.BuildDedupeKey("claude", "a:b", "c")
	k2 := kit.BuildDedupeKey("claude", "a", "b:c")
	k3 := kit.BuildDedupeKey("claude", "a%3Ab", "c")
	if k1 == k2 || k1 == k3 || k2 == k3 {
		t.Fatalf("BuildDedupeKey collision: k1=%q k2=%q k3=%q", k1, k2, k3)
	}

	lp1 := kit.BuildDedupeKeyLengthPrefixed("codex", "a:b", "c")
	lp2 := kit.BuildDedupeKeyLengthPrefixed("codex", "a", "b:c")
	if lp1 == lp2 {
		t.Fatalf("BuildDedupeKeyLengthPrefixed collision: %q vs %q", lp1, lp2)
	}

	g := kit.NewDedupeGuard()
	if !g.CheckAndMark(k1) {
		t.Fatal("first CheckAndMark returned false")
	}
	if g.CheckAndMark(k1) {
		t.Fatal("duplicate CheckAndMark returned true")
	}
	if !g.Has(k1) || g.Has(k2) {
		t.Fatal("Has mismatch")
	}
	u1 := g.AllocateUnique(k1)
	if u1 == k1 || !strings.HasPrefix(u1, k1+":") {
		t.Fatalf("AllocateUnique(%q) = %q", k1, u1)
	}
	u2 := g.AllocateUnique(k1)
	if u2 == u1 || u2 == k1 {
		t.Fatalf("second AllocateUnique(%q) collided: %q", k1, u2)
	}
	if g.Len() != 3 {
		t.Fatalf("Len() = %d, want 3", g.Len())
	}
}

func TestBoundedSetFIFO(t *testing.T) {
	s := kit.NewBoundedSet(2)
	s.Add("a")
	s.Add("b")
	if !s.Has("a") || !s.Has("b") {
		t.Fatal("expected a and b in set")
	}
	s.Add("c") // evicts "a"
	if s.Has("a") || !s.Has("b") || !s.Has("c") {
		t.Fatal("expected FIFO eviction of a")
	}
	// Re-adding existing element should not evict.
	s.Add("b")
	if !s.Has("b") || !s.Has("c") {
		t.Fatal("re-add unexpectedly evicted")
	}
}

func TestFlexJSONDecoding(t *testing.T) {
	type sample struct {
		Str kit.FlexString     `json:"str"`
		B   kit.FlexBool       `json:"b"`
		F   kit.FlexFloat64Ptr `json:"f"`
		I   kit.FlexInt64Ptr   `json:"i"`
		Obj json.RawMessage    `json:"obj"`
		Arr json.RawMessage    `json:"arr"`
	}

	// Hostile types for every field must decode without error.
	hostile := `{"str":["not","a","str"],"b":"yes","f":"NaN","i":3.14,"obj":"a string","arr":{"not":"array"}}`
	var s sample
	if err := json.Unmarshal([]byte(hostile), &s); err != nil {
		t.Fatalf("hostile types returned error: %v", err)
	}
	if s.Str != "" || bool(s.B) || s.F.Val != nil || s.I.Val != nil {
		t.Fatalf("expected zero values for mismatched types, got %+v", s)
	}
	var objDst map[string]any
	if kit.DecodeJSONObjectIfObject(s.Obj, &objDst) {
		t.Fatal("DecodeJSONObjectIfObject accepted string")
	}
	var arrDst []any
	if kit.DecodeJSONArrayIfArray(s.Arr, &arrDst) {
		t.Fatal("DecodeJSONArrayIfArray accepted object")
	}

	// Valid types decode properly.
	valid := `{"str":"ok","b":true,"f":1.25,"i":42,"obj":{"k":"v"},"arr":[1,2]}`
	var v sample
	if err := json.Unmarshal([]byte(valid), &v); err != nil {
		t.Fatalf("valid JSON failed: %v", err)
	}
	if v.Str != "ok" || !bool(v.B) || v.F.Val == nil || *v.F.Val != 1.25 || v.I.Val == nil || *v.I.Val != 42 {
		t.Fatalf("unexpected decoded values: %+v", v)
	}
	if !kit.DecodeJSONObjectIfObject(v.Obj, &objDst) || objDst["k"] != "v" {
		t.Fatalf("DecodeJSONObjectIfObject failed: %+v", objDst)
	}
	if !kit.DecodeJSONArrayIfArray(v.Arr, &arrDst) || len(arrDst) != 2 {
		t.Fatalf("DecodeJSONArrayIfArray failed: %+v", arrDst)
	}
}

func TestNormalizeTimestampStrict_NoFabrication(t *testing.T) {
	if got := kit.NormalizeTimestampStrict("2026-11-28T10:00:01+02:00"); got != "2026-11-28T08:00:01Z" {
		t.Fatalf("got %q, want UTC RFC3339", got)
	}
	for _, bad := range []string{"", "not-a-ts", "0000-01-01T00:00:00Z", "1234567890", "2026-13-99T00:00:00Z"} {
		if got := kit.NormalizeTimestampStrict(bad); got != "" {
			t.Fatalf("NormalizeTimestampStrict(%q) = %q, want empty (never fabricate)", bad, got)
		}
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
		if got := kit.JSONEncodedStringLen(s); got != len(b) {
			t.Fatalf("JSONEncodedStringLen(%q) = %d, want %d", s, got, len(b))
		}
	}
}

func TestEmitter_DegradesHostileRecordsAndPreservesMetrics(t *testing.T) {
	var emitted []convert.Record
	em, err := kit.NewEmitter(kit.Config{
		Harness:       "claude",
		ParserVersion: "claude-1",
		AgentName:     "claude-code",
	}, func(r convert.Record) error {
		emitted = append(emitted, r)
		return nil
	})
	if err != nil {
		t.Fatalf("NewEmitter: %v", err)
	}

	sess := em.Sessions().Ensure("sess-1", ".claude/projects/-w/sess-1.jsonl", false, "", "")
	sess.RecordParseError(strings.Repeat("é", 400))

	inTok := int64(120)
	outTok := int64(30)
	badTS := "bad-ts"
	calls := 1
	// 1. Invalid ATIF step (bad timestamp + disallowed metrics.extra.scion key).
	if err := em.EmitStep("sess-1", &atifv18.Step{
		StepID:       em.Sessions().NextStepID("sess-1"),
		Timestamp:    &badTS,
		Source:       "agent",
		Message:      atifv18.TextMessage("hi"),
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
	}); err != nil {
		t.Fatalf("EmitStep bad: %v", err)
	}

	// 2. Hostile oversized ATIF step (escapable control bytes + invalid UTF-8 + many tool calls).
	tcs := make([]atifv18.ToolCall, 0, 128)
	obs := make([]atifv18.ObservationResult, 0, 128)
	for i := 0; i < 128; i++ {
		cid := fmt.Sprintf("tc_%d", i)
		tcs = append(tcs, atifv18.ToolCall{
			ToolCallID:   cid,
			FunctionName: "Bash",
			Arguments:    map[string]any{"cmd": strings.Repeat("<\x01\xff", 4000)},
		})
		mc := atifv18.TextMessage(strings.Repeat("\x01\xff<>", 8000))
		obs = append(obs, atifv18.ObservationResult{
			SourceCallID: &cid,
			Content:      &mc,
		})
	}
	if err := em.EmitStep("sess-1", &atifv18.Step{
		StepID:       em.Sessions().NextStepID("sess-1"),
		Source:       "agent",
		Message:      atifv18.TextMessage(strings.Repeat("\x01", 300_000)),
		ToolCalls:    tcs,
		Observation:  &atifv18.Observation{Results: obs},
		LLMCallCount: &calls,
		Metrics:      &atifv18.Metrics{PromptTokens: &inTok, CompletionTokens: &outTok},
	}); err != nil {
		t.Fatalf("EmitStep oversized: %v", err)
	}

	// 3. Invalid usage_record (oversized model, bad dedupe prefix, invalid calls/status).
	if err := em.EmitUsage(telemetrycontract.UsageRecordInput{
		SessionID:   "sess-1",
		DedupeKey:   "wrong:" + strings.Repeat("x", 1_500_000),
		EventTS:     "2026-11-28T10:00:01Z",
		Model:       strings.Repeat("<", 300_000),
		Status:      "bogus",
		Calls:       0,
		Input:       &inTok,
		Output:      &outTok,
		TokenStatus: "bogus",
	}); err != nil {
		t.Fatalf("EmitUsage bad: %v", err)
	}

	// 4. Usage record without valid timestamp must be dropped (never fabricate timestamp).
	if err := em.EmitUsage(telemetrycontract.UsageRecordInput{
		SessionID:   "sess-1",
		DedupeKey:   "claude:no-ts",
		EventTS:     "not-a-timestamp",
		Model:       "m",
		Status:      telemetrycontract.UsageRecordStatusOK,
		Calls:       1,
		TokenStatus: telemetrycontract.TokenStatusReported,
	}); err != nil {
		t.Fatalf("EmitUsage no-ts: %v", err)
	}

	// 5. Duplicate valid usage_record must be skipped and counted.
	validUsage := telemetrycontract.UsageRecordInput{
		SessionID:   "sess-1",
		DedupeKey:   "claude:dup-key",
		EventTS:     "2026-11-28T10:00:02Z",
		Model:       "claude-sonnet-4-6",
		ModelSource: telemetrycontract.ModelSourceEvent,
		Status:      telemetrycontract.UsageRecordStatusOK,
		Calls:       1,
		Input:       &inTok,
		Output:      &outTok,
		TokenStatus: telemetrycontract.TokenStatusReported,
	}
	if err := em.EmitUsage(validUsage); err != nil {
		t.Fatalf("EmitUsage valid 1: %v", err)
	}
	if err := em.EmitUsage(validUsage); err != nil {
		t.Fatalf("EmitUsage valid 2 (dup): %v", err)
	}

	// 6. Emit aggregated session_meta; calling twice must return an error so
	// converters cannot silently drop per-file session_meta stats.
	if err := em.EmitAllSessionMeta("", nil); err != nil {
		t.Fatalf("EmitAllSessionMeta 1: %v", err)
	}
	if err := em.EmitAllSessionMeta("", nil); err == nil {
		t.Fatalf("EmitAllSessionMeta 2: expected duplicate session_meta error, got nil")
	}

	// Validate every emitted record.
	prevStep := 0
	var metaCount int
	var usageCount int
	for i, rec := range emitted {
		line, err := convert.MarshalRecord(rec)
		if err != nil {
			t.Fatalf("rec %d marshal: %v", i, err)
		}
		if len(line) > telemetrycontract.MaxNormalizerLineBytes {
			t.Fatalf("rec %d exceeded 1 MiB: %d", i, len(line))
		}
		if err := convert.ValidateRecordLine(rec.Type, line, "claude", prevStep); err != nil {
			t.Fatalf("rec %d (%s) failed validation: %v", i, rec.Type, err)
		}
		switch rec.Type {
		case convert.RecordTypeATIFStep:
			prevStep = rec.ATIFStep.StepID
			if rec.ATIFStep.Metrics == nil || *rec.ATIFStep.Metrics.PromptTokens != 120 {
				t.Fatalf("rec %d lost prompt_tokens", i)
			}
		case convert.RecordTypeUsage:
			usageCount++
		case convert.RecordTypeSessionMeta:
			metaCount++
			pe, ok := rec.SessionMeta.Stats["parse_error"].(map[string]any)
			if !ok {
				t.Fatalf("missing stats.parse_error: %+v", rec.SessionMeta.Stats)
			}
			fe, _ := pe["first_error"].(string)
			if utf8.RuneCountInString(fe) > 256 {
				t.Fatalf("first_error exceeded 256 runes: %d", utf8.RuneCountInString(fe))
			}
			if rec.SessionMeta.Stats["duplicate_usage_skipped"] != 1 {
				t.Fatalf("duplicate_usage_skipped = %v, want 1", rec.SessionMeta.Stats["duplicate_usage_skipped"])
			}
			if rec.SessionMeta.Stats["degraded_records"] != 3 {
				t.Fatalf("degraded_records = %v, want 3 (bad step + bad usage + dropped no-ts usage)", rec.SessionMeta.Stats["degraded_records"])
			}
		}
	}
	if metaCount != 1 {
		t.Fatalf("session_meta count = %d, want 1", metaCount)
	}
	if usageCount != 2 {
		t.Fatalf("usage_record count = %d, want 2 (1 degraded + 1 valid; dup skipped, no-ts dropped)", usageCount)
	}
}

func TestSessionTracker_MaxSessionsCapAndLongSessionID(t *testing.T) {
	var emitted []convert.Record
	em, err := kit.NewEmitter(kit.Config{
		Harness:           "claude",
		ParserVersion:     "claude-1",
		AgentName:         "claude-code",
		MaxSessionsPerRun: 2,
	}, func(r convert.Record) error {
		emitted = append(emitted, r)
		return nil
	})
	if err != nil {
		t.Fatalf("NewEmitter: %v", err)
	}

	longSID := strings.Repeat("S", 400)
	s1 := em.Sessions().Ensure(longSID, ".claude/projects/-w/s1.jsonl", false, "", "")
	s2 := em.Sessions().Ensure("s2", ".claude/projects/-w/s2.jsonl", false, "", "")
	s3 := em.Sessions().Ensure("s3", ".claude/projects/-w/s3.jsonl", false, "", "")

	if len(s1.SessionID) > kit.MaxSessionIDBytes || !strings.HasPrefix(s1.SessionID, "h:") {
		t.Fatalf("long session_id not capped: %q (len=%d)", s1.SessionID, len(s1.SessionID))
	}
	if s1.IndexOnly || s2.IndexOnly {
		t.Fatal("first 2 sessions should not be index-only")
	}
	if !s3.IndexOnly {
		t.Fatal("3rd session should be index-only when MaxSessionsPerRun=2")
	}

	// Emit a step for each session using its normalized Session.SessionID; s3's step must be suppressed.
	for _, sid := range []string{s1.SessionID, s2.SessionID, s3.SessionID} {
		if err := em.EmitStep(sid, &atifv18.Step{
			StepID:  em.Sessions().NextStepID(sid),
			Source:  "user",
			Message: atifv18.TextMessage("hi"),
			Extra:   map[string]any{"scion": map[string]any{"scion_input_channel": "unknown"}},
		}); err != nil {
			t.Fatalf("EmitStep %s: %v", sid, err)
		}
	}
	if err := em.EmitAllSessionMeta("", nil); err != nil {
		t.Fatalf("EmitAllSessionMeta: %v", err)
	}

	stepSessions := map[string]int{}
	metas := map[string]*convert.SessionMeta{}
	for _, rec := range emitted {
		switch rec.Type {
		case convert.RecordTypeATIFStep:
			stepSessions[rec.SessionID]++
		case convert.RecordTypeSessionMeta:
			metas[rec.SessionMeta.SessionID] = rec.SessionMeta
		}
	}
	if stepSessions[s1.SessionID] != 1 || stepSessions["s2"] != 1 || stepSessions["s3"] != 0 {
		t.Fatalf("unexpected step counts: %+v", stepSessions)
	}
	m3 := metas["s3"]
	if m3 == nil {
		t.Fatal("missing session_meta for index-only session s3")
	}
	if m3.Stats["index_only"] != true || m3.Stats["index_only_reason"] != kit.IndexOnlyReasonMaxSessions || m3.Stats["suppressed_steps"] != 1 {
		t.Fatalf("unexpected index-only stats for s3: %+v", m3.Stats)
	}
}

func TestEmitter_DedupeInvalidKeyVariants(t *testing.T) {
	inTok := int64(50)
	outTok := int64(10)
	cases := []struct {
		name string
		rec  telemetrycontract.UsageRecordInput
	}{
		{
			name: "missing_harness_prefix",
			rec: telemetrycontract.UsageRecordInput{
				SessionID:   "sess-dup",
				DedupeKey:   "req-123",
				EventTS:     "2026-11-28T10:00:01Z",
				Model:       "claude-sonnet-4-6",
				Status:      telemetrycontract.UsageRecordStatusOK,
				Calls:       1,
				Input:       &inTok,
				Output:      &outTok,
				TokenStatus: telemetrycontract.TokenStatusReported,
			},
		},
		{
			name: "oversized_key_with_empty_status",
			rec: telemetrycontract.UsageRecordInput{
				SessionID:   "sess-dup",
				DedupeKey:   "claude:" + strings.Repeat("a", 800),
				EventTS:     "2026-11-28T10:00:01Z",
				Model:       "claude-sonnet-4-6",
				Status:      "",
				Calls:       1,
				Input:       &inTok,
				Output:      &outTok,
				TokenStatus: telemetrycontract.TokenStatusReported,
			},
		},
		{
			name: "escaped_long_key_with_bad_token_status",
			rec: telemetrycontract.UsageRecordInput{
				SessionID:   "sess-dup",
				DedupeKey:   kit.BuildDedupeKey("claude", strings.Repeat(":", 256), strings.Repeat(":", 256)),
				EventTS:     "2026-11-28T10:00:01Z",
				Model:       "claude-sonnet-4-6",
				Status:      telemetrycontract.UsageRecordStatusOK,
				Calls:       1,
				Input:       &inTok,
				Output:      &outTok,
				TokenStatus: "invalid_status",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var usageEmitted []telemetrycontract.UsageRecordInput
			var meta *convert.SessionMeta
			em, err := kit.NewEmitter(kit.Config{
				Harness:       "claude",
				ParserVersion: "claude-1",
				AgentName:     "claude-code",
			}, func(r convert.Record) error {
				switch r.Type {
				case convert.RecordTypeUsage:
					usageEmitted = append(usageEmitted, *r.Usage)
				case convert.RecordTypeSessionMeta:
					meta = r.SessionMeta
				}
				return nil
			})
			if err != nil {
				t.Fatalf("NewEmitter: %v", err)
			}
			em.Sessions().Ensure("sess-dup", ".claude/projects/-w/sess-dup.jsonl", false, "", "")

			for i := 0; i < 3; i++ {
				if err := em.EmitUsage(tc.rec); err != nil {
					t.Fatalf("EmitUsage %d: %v", i, err)
				}
			}
			if err := em.EmitAllSessionMeta("", nil); err != nil {
				t.Fatalf("EmitAllSessionMeta: %v", err)
			}
			if len(usageEmitted) != 1 {
				t.Fatalf("emitted %d usage records, want 1 (duplicates must be skipped)", len(usageEmitted))
			}
			if meta == nil {
				t.Fatal("missing session_meta")
			}
			if got := meta.Stats["duplicate_usage_skipped"]; got != 2 {
				t.Fatalf("duplicate_usage_skipped = %v, want 2", got)
			}
		})
	}
}

func TestSessionTracker_CustomLimitsSyncedWithEmitter(t *testing.T) {
	sessions := kit.NewSessionTrackerWithLimits(kit.UnlimitedSessions, 528, "")
	var metas []*convert.SessionMeta
	em, err := kit.NewEmitter(kit.Config{
		Harness:       "claude",
		ParserVersion: "claude-1",
		AgentName:     "claude-code",
		Sessions:      sessions,
	}, func(r convert.Record) error {
		if r.Type == convert.RecordTypeSessionMeta {
			metas = append(metas, r.SessionMeta)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("NewEmitter: %v", err)
	}
	// A 300-byte session ID stays intact under the 528-byte legacy limit.
	sid300 := strings.Repeat("a", 300)
	s := em.Sessions().Ensure(sid300, ".claude/projects/-w/s.jsonl", false, "", "")
	if s.SessionID != sid300 {
		t.Fatalf("300-byte session_id unexpectedly hashed under 528 limit: %q", s.SessionID)
	}
	if err := em.EmitAllSessionMeta("", nil); err != nil {
		t.Fatalf("EmitAllSessionMeta: %v", err)
	}
	if len(metas) != 1 || metas[0].SessionID != sid300 {
		t.Fatalf("emitted session_meta did not preserve 300-byte session_id: %+v", metas)
	}
}

func TestEmitter_EmptySessionIDNormalizedConsistently(t *testing.T) {
	var emitted []convert.Record
	em, err := kit.NewEmitter(kit.Config{
		Harness:       "claude",
		ParserVersion: "claude-1",
		AgentName:     "claude-code",
	}, func(r convert.Record) error {
		emitted = append(emitted, r)
		return nil
	})
	if err != nil {
		t.Fatalf("NewEmitter: %v", err)
	}

	sess := em.Sessions().Ensure("", ".claude/projects/-w/.jsonl", false, "", "")
	if sess.SessionID != kit.DefaultUnknownSessionID {
		t.Fatalf("Ensure(\"\").SessionID = %q, want %q", sess.SessionID, kit.DefaultUnknownSessionID)
	}
	calls := 1
	if err := em.EmitStep(sess.SessionID, &atifv18.Step{
		StepID:       em.Sessions().NextStepID(sess.SessionID),
		Source:       "agent",
		Message:      atifv18.TextMessage("hello"),
		LLMCallCount: &calls,
	}); err != nil {
		t.Fatalf("EmitStep: %v", err)
	}
	inTok := int64(10)
	if err := em.EmitUsage(telemetrycontract.UsageRecordInput{
		SessionID:   sess.SessionID,
		DedupeKey:   "claude:empty-sid:1",
		EventTS:     "2026-11-28T10:00:00Z",
		Model:       "claude-sonnet-4-6",
		Status:      telemetrycontract.UsageRecordStatusOK,
		Calls:       1,
		Input:       &inTok,
		TokenStatus: telemetrycontract.TokenStatusReported,
	}); err != nil {
		t.Fatalf("EmitUsage: %v", err)
	}
	if err := em.EmitAllSessionMeta("2.1.296", nil); err != nil {
		t.Fatalf("EmitAllSessionMeta: %v", err)
	}

	if len(emitted) != 3 {
		t.Fatalf("got %d emitted records, want 3", len(emitted))
	}
	var stepSID, usageSID, metaSID string
	var metaCount int
	for i, rec := range emitted {
		line, err := convert.MarshalRecord(rec)
		if err != nil {
			t.Fatalf("rec %d marshal: %v", i, err)
		}
		if err := convert.ValidateRecordLine(rec.Type, line, "claude", 0); err != nil {
			t.Fatalf("rec %d (%s) failed validation: %v", i, rec.Type, err)
		}
		switch rec.Type {
		case convert.RecordTypeATIFStep:
			stepSID = rec.SessionID
		case convert.RecordTypeUsage:
			usageSID = rec.Usage.SessionID
		case convert.RecordTypeSessionMeta:
			metaCount++
			metaSID = rec.SessionMeta.SessionID
		}
	}
	if metaCount != 1 {
		t.Fatalf("meta count = %d, want 1", metaCount)
	}
	if metaSID != kit.DefaultUnknownSessionID || stepSID != metaSID || usageSID != metaSID {
		t.Fatalf("session_id mismatch: step=%q usage=%q meta=%q (want all %q)", stepSID, usageSID, metaSID, kit.DefaultUnknownSessionID)
	}
}

func TestSession_AddStatIgnoresReservedKeys(t *testing.T) {
	sess := &kit.Session{SessionID: "s1", NativeRelativePath: ".claude/projects/-w/s1.jsonl"}
	sess.AddStat("parse_error", 1)
	sess.AddStat("steps_emitted", 99)
	sess.AddStat("usage_records_emitted", 99)
	sess.AddStat("duplicate_usage_skipped", 99)
	sess.AddStat("degraded_records", 99)
	sess.AddStat("index_only", 1)
	sess.AddStat("index_only_reason", 1)
	sess.AddStat("suppressed_steps", 99)
	sess.AddStat("custom_counter", 7)

	meta := kit.BuildSessionMeta(sess, "claude-code", "claude-1", "2.1.296", nil)
	if _, hasPE := meta.Stats["parse_error"]; hasPE {
		t.Fatalf("AddStat overwrote reserved parse_error: %+v", meta.Stats)
	}
	if meta.Stats["steps_emitted"] != 0 || meta.Stats["usage_records_emitted"] != 0 {
		t.Fatalf("AddStat overwrote reserved counters: %+v", meta.Stats)
	}
	if meta.Stats["custom_counter"] != 7 {
		t.Fatalf("custom_counter = %v, want 7", meta.Stats["custom_counter"])
	}
}

func TestEmitter_DroppedBadTimestampDoesNotConsumeDedupeKey(t *testing.T) {
	var emitted []telemetrycontract.UsageRecordInput
	em, err := kit.NewEmitter(kit.Config{
		Harness:       "claude",
		ParserVersion: "claude-1",
		AgentName:     "claude-code",
	}, func(r convert.Record) error {
		if r.Type == convert.RecordTypeUsage && r.Usage != nil {
			emitted = append(emitted, *r.Usage)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("NewEmitter: %v", err)
	}
	em.Sessions().Ensure("s1", ".claude/projects/-w/s1.jsonl", false, "", "")

	inTok := int64(42)
	// First record has bad timestamp -> dropped (must NOT mark dedupe_key).
	if err := em.EmitUsage(telemetrycontract.UsageRecordInput{
		SessionID:   "s1",
		DedupeKey:   "claude:retry-ts:1",
		EventTS:     "not-a-timestamp",
		Model:       "claude-sonnet-4-6",
		Status:      telemetrycontract.UsageRecordStatusOK,
		Calls:       1,
		Input:       &inTok,
		TokenStatus: telemetrycontract.TokenStatusReported,
	}); err != nil {
		t.Fatalf("EmitUsage bad ts: %v", err)
	}
	// Second record with same dedupe_key and valid timestamp MUST emit.
	if err := em.EmitUsage(telemetrycontract.UsageRecordInput{
		SessionID:   "s1",
		DedupeKey:   "claude:retry-ts:1",
		EventTS:     "2026-11-28T10:00:01Z",
		Model:       "claude-sonnet-4-6",
		Status:      telemetrycontract.UsageRecordStatusOK,
		Calls:       1,
		Input:       &inTok,
		TokenStatus: telemetrycontract.TokenStatusReported,
	}); err != nil {
		t.Fatalf("EmitUsage valid ts: %v", err)
	}
	if len(emitted) != 1 || emitted[0].DedupeKey != "claude:retry-ts:1" {
		t.Fatalf("expected second valid record to be emitted after dropped bad-ts record, got %+v", emitted)
	}
}

func TestEmitter_InvalidUTF8DedupeAndSessionCollisions(t *testing.T) {
	var lines [][]byte
	em, err := kit.NewEmitter(kit.Config{
		Harness:       "claude",
		ParserVersion: "claude-1",
		AgentName:     "claude-code",
	}, func(r convert.Record) error {
		b, err := convert.MarshalRecord(r)
		if err != nil {
			return err
		}
		lines = append(lines, b)
		return nil
	})
	if err != nil {
		t.Fatalf("NewEmitter: %v", err)
	}

	// Sessions differing only in invalid UTF-8 bytes or literal U+FFFD must
	// normalize to ONE session_id and produce sequential steps 1, 2, 3 and ONE meta.
	var normSID string
	for _, sid := range []string{"a\xff", "a\xfe", "a\ufffd"} {
		sess := em.Sessions().Ensure(sid, ".claude/projects/-w/a.jsonl", false, "", "")
		normSID = sess.SessionID
		if err := em.EmitStep(sess.SessionID, &atifv18.Step{
			StepID:  em.Sessions().NextStepID(sess.SessionID),
			Source:  "user",
			Message: atifv18.TextMessage("hi"),
			Extra:   map[string]any{"scion": map[string]any{"scion_input_channel": "unknown"}},
		}); err != nil {
			t.Fatalf("EmitStep(%q): %v", sid, err)
		}
	}

	// Usage keys differing only in invalid UTF-8 bytes or literal U+FFFD must
	// collapse to a single emitted row with duplicate_usage_skipped == 2.
	inTok := int64(10)
	for _, rawKey := range []string{
		kit.BuildDedupeKey("claude", "msg\xff", "r"),
		kit.BuildDedupeKey("claude", "msg\xfe", "r"),
		kit.BuildDedupeKey("claude", "msg\ufffd", "r"),
	} {
		if err := em.EmitUsage(telemetrycontract.UsageRecordInput{
			SessionID:   normSID,
			DedupeKey:   rawKey,
			EventTS:     "2026-11-28T10:00:00Z",
			Model:       "claude-sonnet-4-6",
			Status:      telemetrycontract.UsageRecordStatusOK,
			Calls:       1,
			Input:       &inTok,
			TokenStatus: telemetrycontract.TokenStatusReported,
		}); err != nil {
			t.Fatalf("EmitUsage(%q): %v", rawKey, err)
		}
	}
	if err := em.EmitAllSessionMeta("2.1.296", nil); err != nil {
		t.Fatalf("EmitAllSessionMeta: %v", err)
	}

	// Expect 3 steps + 1 usage + 1 meta = 5 lines.
	if len(lines) != 5 {
		t.Fatalf("got %d lines, want 5 (3 steps + 1 deduped usage + 1 meta)", len(lines))
	}
}

func TestEmitter_HostileShapeGateAndDegradedWireValidation(t *testing.T) {
	var lines [][]byte
	em, err := kit.NewEmitter(kit.Config{
		Harness:            "claude",
		ParserVersion:      "claude-1",
		AgentName:          "claude-code",
		ShapeGateRequestID: func(raw string) string { return raw }, // hostile pass-through
	}, func(r convert.Record) error {
		b, err := convert.MarshalRecord(r)
		if err != nil {
			return err
		}
		lines = append(lines, b)
		return nil
	})
	if err != nil {
		t.Fatalf("NewEmitter: %v", err)
	}
	em.Sessions().Ensure("s1", ".claude/projects/-w/s1.jsonl", false, "", "")

	inTok := int64(25)
	// 300 KB of '<' expands 6x to 1.8 MB in JSON; hostile ShapeGate returns it verbatim.
	if err := em.EmitUsage(telemetrycontract.UsageRecordInput{
		SessionID:            "s1",
		NativeRequestIDRaw:   strings.Repeat("<", 300_000),
		DedupeKey:            "claude:hostile-sg",
		EventTS:              "2026-11-28T10:00:00Z",
		Model:                "claude-sonnet-4-6",
		ServiceTier:          strings.Repeat("<", 200_000),
		ReportedCostCurrency: strings.Repeat("<", 200_000),
		ReportedCostSource:   strings.Repeat("<", 200_000),
		Status:               telemetrycontract.UsageRecordStatusOK,
		Calls:                1,
		Input:                &inTok,
		TokenStatus:          telemetrycontract.TokenStatusReported,
	}); err != nil {
		t.Fatalf("EmitUsage: %v", err)
	}
	if err := em.EmitAllSessionMeta("2.1.296", nil); err != nil {
		t.Fatalf("EmitAllSessionMeta: %v", err)
	}
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2", len(lines))
	}
	for i, l := range lines {
		if len(l) > telemetrycontract.MaxNormalizerLineBytes {
			t.Fatalf("line %d exceeded 1 MiB: %d bytes", i, len(l))
		}
	}
}

func TestEmitter_SequentialStepIDRepairAndUnensuredGuardAndHashPrefix(t *testing.T) {
	var emitted []convert.Record
	em, err := kit.NewEmitter(kit.Config{
		Harness:       "claude",
		ParserVersion: "claude-1",
		AgentName:     "claude-code",
	}, func(r convert.Record) error {
		emitted = append(emitted, r)
		return nil
	})
	if err != nil {
		t.Fatalf("NewEmitter: %v", err)
	}

	// O1: un-ensured session must return an error.
	if err := em.EmitStep("ghost", &atifv18.Step{StepID: 1, Source: "agent", Message: atifv18.TextMessage("x")}); err == nil {
		t.Fatal("expected error for EmitStep on un-ensured session")
	}
	inTok := int64(1)
	if err := em.EmitUsage(telemetrycontract.UsageRecordInput{
		SessionID: "ghost2", DedupeKey: "claude:g", EventTS: "2026-11-28T10:00:00Z",
		Status: "ok", Calls: 1, Input: &inTok, TokenStatus: telemetrycontract.TokenStatusReported,
	}); err == nil {
		t.Fatal("expected error for EmitUsage on un-ensured session")
	}

	// O2: literal "h:<sha(long)>" must NOT collide with long session id.
	longSID := strings.Repeat("L", 300)
	litSID := "h:" + kit.SHA256Hex16(longSID)
	a := em.Sessions().Ensure(longSID, ".claude/projects/-w/a.jsonl", false, "", "")
	b := em.Sessions().Ensure(litSID, ".claude/projects/-w/b.jsonl", false, "", "")
	if a == b || a.SessionID == b.SessionID {
		t.Fatalf("literal h: session_id collided with hashed long session_id: %q == %q", a.SessionID, b.SessionID)
	}

	// R3: non-sequential step IDs (5, then 10, then MaxInt32) are repaired to 1, 2, 3.
	em.Sessions().Ensure("seq", ".claude/projects/-w/seq.jsonl", false, "", "")
	for _, rawID := range []int{5, 10, 2147483647} {
		if err := em.EmitStep("seq", &atifv18.Step{
			StepID:  rawID,
			Source:  "agent",
			Message: atifv18.TextMessage("ok"),
		}); err != nil {
			t.Fatalf("EmitStep(%d): %v", rawID, err)
		}
	}
	if len(emitted) != 3 {
		t.Fatalf("got %d steps, want 3", len(emitted))
	}
	for i, rec := range emitted {
		if rec.ATIFStep.StepID != i+1 {
			t.Fatalf("step %d has StepID=%d, want %d", i, rec.ATIFStep.StepID, i+1)
		}
	}
}

func TestEmitter_DegradesHostileInvalidUTF8PathsWithoutError(t *testing.T) {
	cases := []struct {
		name  string
		rel   string
		isSub bool
	}{
		{
			name:  "subagent_contiguous_300x2_invalid_bytes",
			rel:   ".claude/projects/-workspace/" + strings.Repeat("\xff", 300) + "/subagents/agent-" + strings.Repeat("\xff", 300) + ".jsonl",
			isSub: true,
		},
		{
			name:  "non_subagent_contiguous_900_invalid_bytes",
			rel:   ".claude/projects/-workspace/" + strings.Repeat("\xff", 900) + ".jsonl",
			isSub: false,
		},
		{
			name:  "subagent_interleaved_400_invalid_bytes_expands_over_1024",
			rel:   ".claude/projects/-workspace/" + strings.Repeat("a\xff", 200) + "/subagents/agent-" + strings.Repeat("a\xff", 200) + ".jsonl",
			isSub: true,
		},
		{
			name:  "non_subagent_interleaved_450_invalid_bytes_expands_over_1024",
			rel:   ".claude/projects/-workspace/" + strings.Repeat("a\xff", 450) + ".jsonl",
			isSub: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if len(tc.rel) > 1024 {
				t.Fatalf("test setup bug: raw path length %d > 1024", len(tc.rel))
			}
			var lines [][]byte
			em, err := kit.NewEmitter(kit.Config{
				Harness:       "claude",
				ParserVersion: "claude-1",
				AgentName:     "claude-code",
			}, func(r convert.Record) error {
				b, mErr := convert.MarshalRecord(r)
				if mErr != nil {
					return mErr
				}
				lines = append(lines, b)
				return nil
			})
			if err != nil {
				t.Fatalf("NewEmitter: %v", err)
			}
			var parentPtr *string
			if tc.isSub {
				p := "parent-sess"
				parentPtr = &p
			}
			if err := em.EmitSessionMeta(&convert.SessionMeta{
				SessionID:          "s-hostile-path",
				NativeRelativePath: tc.rel,
				Agent:              atifv18.Agent{Name: "claude-code", Version: "2.1.0"},
				IsSubagent:         tc.isSub,
				ParentSessionID:    parentPtr,
			}); err != nil {
				t.Fatalf("EmitSessionMeta returned hard error on hostile invalid-UTF-8 path: %v", err)
			}
			if len(lines) != 1 {
				t.Fatalf("got %d lines, want 1", len(lines))
			}
			if err := convert.ValidateRecordLine(convert.RecordTypeSessionMeta, lines[0], "claude", 0); err != nil {
				t.Fatalf("emitted session_meta failed wire validation: %v\nline=%s", err, lines[0])
			}
		})
	}
}

func TestEmitter_RejectsRawIDAndPreventsHashPrefixCollision(t *testing.T) {
	var emitted []convert.Record
	em, err := kit.NewEmitter(kit.Config{
		Harness:       "claude",
		ParserVersion: "claude-1",
		AgentName:     "claude-code",
	}, func(r convert.Record) error {
		emitted = append(emitted, r)
		return nil
	})
	if err != nil {
		t.Fatalf("NewEmitter: %v", err)
	}

	s := em.Sessions()
	longRaw := strings.Repeat("A", 300)
	a := s.Ensure(longRaw, ".claude/projects/-workspace/a.jsonl", false, "", "")
	// Raw ID of session B literally equals the normalized "h:..." ID of session A.
	b := s.Ensure(a.SessionID, ".claude/projects/-workspace/b.jsonl", false, "", "")
	if a.SessionID == b.SessionID {
		t.Fatalf("expected distinct normalized IDs, both %q", a.SessionID)
	}

	// Passing raw un-normalized ID must be rejected in strict mode (no dual lookup).
	if err := em.EmitStep(longRaw, &atifv18.Step{StepID: 1, Source: "user", Message: atifv18.TextMessage("raw")}); err == nil {
		t.Fatal("expected error when passing raw un-normalized session ID to EmitStep")
	}

	// Passing normalized IDs routes each step cleanly to its own session.
	if err := em.EmitStep(a.SessionID, &atifv18.Step{
		StepID:  s.NextStepID(a.SessionID),
		Source:  "user",
		Message: atifv18.TextMessage("from A"),
	}); err != nil {
		t.Fatalf("EmitStep(A): %v", err)
	}
	if err := em.EmitStep(b.SessionID, &atifv18.Step{
		StepID:  s.NextStepID(b.SessionID),
		Source:  "user",
		Message: atifv18.TextMessage("from B"),
	}); err != nil {
		t.Fatalf("EmitStep(B): %v", err)
	}
	if err := em.EmitAllSessionMeta("2.1.0", nil); err != nil {
		t.Fatalf("EmitAllSessionMeta: %v", err)
	}

	stepsBySession := map[string]int{}
	for _, r := range emitted {
		if r.Type == convert.RecordTypeATIFStep {
			stepsBySession[r.SessionID]++
		}
	}
	if stepsBySession[a.SessionID] != 1 || stepsBySession[b.SessionID] != 1 {
		t.Fatalf("expected 1 step each for A (%s) and B (%s), got %+v", a.SessionID, b.SessionID, stepsBySession)
	}
}

func TestSanitizeUTF8_MatchesJSONRoundTripAndPreservesRunLength(t *testing.T) {
	// Verify NormalizeSessionID matches Go encoding/json's per-invalid-byte
	// U+FFFD replacement across single invalid bytes, runs, and truncated UTF-8.
	inputs := []string{
		"plain-ascii",
		"k\xff",
		"k\xff\xfe",
		"k\xff\xfe\x80",
		"k\ufffd",
		"k\ufffd\xff",
		"a\xc3b",
		"a\xe2\x82b",
		"a\xf0\x9f\x98b",
		"valid-\u2603-end",
	}
	for _, raw := range inputs {
		marshaled, err := json.Marshal(raw)
		if err != nil {
			t.Fatalf("json.Marshal(%q): %v", raw, err)
		}
		var want string
		if err := json.Unmarshal(marshaled, &want); err != nil {
			t.Fatalf("json.Unmarshal(%q): %v", raw, err)
		}
		got := kit.NormalizeSessionID(raw, kit.MaxSessionIDBytes)
		if got != want {
			t.Errorf("NormalizeSessionID(%x) = %x, want JSON round-trip %x", []byte(raw), []byte(got), []byte(want))
		}
	}

	// Keys differing only in invalid-byte run length ("claude:x\xff" vs
	// "claude:x\xff\xfe") must BOTH emit with distinct wire keys and 0 duplicates.
	var usageKeys []string
	em, err := kit.NewEmitter(kit.Config{
		Harness:       "claude",
		ParserVersion: "claude-1",
		AgentName:     "claude-code",
	}, func(r convert.Record) error {
		if r.Type == convert.RecordTypeUsage && r.Usage != nil {
			usageKeys = append(usageKeys, r.Usage.DedupeKey)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("NewEmitter: %v", err)
	}
	s1 := em.Sessions().Ensure("sess\xff", ".claude/projects/-w/s1.jsonl", false, "", "")
	s2 := em.Sessions().Ensure("sess\xff\xfe", ".claude/projects/-w/s2.jsonl", false, "", "")
	if s1.SessionID == s2.SessionID {
		t.Fatalf("sessions differing in invalid-byte run length falsely merged: %q", s1.SessionID)
	}

	inTok := int64(10)
	for _, rawKey := range []string{"claude:x\xff", "claude:x\xff\xfe"} {
		if err := em.EmitUsage(telemetrycontract.UsageRecordInput{
			SessionID:   s1.SessionID,
			DedupeKey:   rawKey,
			EventTS:     "2026-11-28T10:00:00Z",
			Model:       "claude-sonnet-4-6",
			Status:      telemetrycontract.UsageRecordStatusOK,
			Calls:       1,
			Input:       &inTok,
			TokenStatus: telemetrycontract.TokenStatusReported,
		}); err != nil {
			t.Fatalf("EmitUsage(%x): %v", []byte(rawKey), err)
		}
	}
	if len(usageKeys) != 2 {
		t.Fatalf("got %d emitted usage keys (%q), want 2 distinct keys", len(usageKeys), usageKeys)
	}
	if usageKeys[0] != "claude:x\ufffd" || usageKeys[1] != "claude:x\ufffd\ufffd" {
		t.Fatalf("unexpected wire usage keys: %q", usageKeys)
	}
	if s1.DuplicateUsageSkipped != 0 {
		t.Fatalf("DuplicateUsageSkipped = %d, want 0", s1.DuplicateUsageSkipped)
	}
}

func TestSortFiles_TransitiveForMixedKinds(t *testing.T) {
	const p = ".gemini/antigravity/state.vscdb"
	s0 := convert.File{NativeRelativePath: p, Kind: telemetrycontract.TrajectoryArtifactKindSnapshot, Generation: 0}
	s2 := convert.File{NativeRelativePath: p, Kind: telemetrycontract.TrajectoryArtifactKindSnapshot, Generation: 2}
	j1 := convert.File{NativeRelativePath: p, Kind: telemetrycontract.TrajectoryArtifactKindJSONLAppend, Generation: 1}

	perms := [][]convert.File{
		{s0, s2, j1},
		{s0, j1, s2},
		{s2, s0, j1},
		{s2, j1, s0},
		{j1, s0, s2},
		{j1, s2, s0},
	}
	for i, perm := range perms {
		got := kit.SortFiles(perm)
		if len(got) != 3 ||
			got[0].Kind != telemetrycontract.TrajectoryArtifactKindJSONLAppend || got[0].Generation != 1 ||
			got[1].Kind != telemetrycontract.TrajectoryArtifactKindSnapshot || got[1].Generation != 2 ||
			got[2].Kind != telemetrycontract.TrajectoryArtifactKindSnapshot || got[2].Generation != 0 {
			t.Errorf("permutation %d: got [(%s,%d), (%s,%d), (%s,%d)], want [(jsonl_append,1), (snapshot,2), (snapshot,0)]",
				i, got[0].Kind, got[0].Generation, got[1].Kind, got[1].Generation, got[2].Kind, got[2].Generation)
		}
	}
}

func TestSanitizeParseError(t *testing.T) {
	tests := []struct {
		name    string
		msg     string
		workDir string
		want    string
	}{
		{
			name:    "empty",
			msg:     "",
			workDir: "/tmp/wd",
			want:    "",
		},
		{
			name:    "workdir_absolute_prefix_with_subpath",
			msg:     "open /tmp/TestRun123/001/snap-999/state.vscdb: no such file",
			workDir: "/tmp/TestRun123/001",
			want:    "open <workdir>: no such file",
		},
		{
			name:    "workdir_relative_prefix",
			msg:     "read scratch/wd-42/foo.db: permission denied",
			workDir: "scratch/wd-42",
			want:    "read <workdir>: permission denied",
		},
		{
			name:    "unix_absolute_path_without_workdir",
			msg:     "open /var/folders/ab/cd/T/snap.db: permission denied",
			workDir: "",
			want:    "open <path>: permission denied",
		},
		{
			name:    "file_uri",
			msg:     "sqlite: unable to open file:///tmp/wd/a.db?mode=ro: err",
			workDir: "",
			want:    "sqlite: unable to open <path>: err",
		},
		{
			name:    "windows_drive_path",
			msg:     `open C:\Users\runner\AppData\Local\Temp\snap.db: access denied`,
			workDir: "",
			want:    "open <path>: access denied",
		},
		{
			name:    "windows_unc_path",
			msg:     `open \\server\share\dir\snap.db: access denied`,
			workDir: "",
			want:    "open <path>: access denied",
		},
		{
			name:    "preserves_http_url_and_relative_path",
			msg:     "see https://example.com/docs/v1 for relative/file.jsonl error",
			workDir: "",
			want:    "see https://example.com/docs/v1 for relative/file.jsonl error",
		},
		{
			name:    "preserves_json_slash_error",
			msg:     "line 5: invalid character '/' looking for beginning of value",
			workDir: "/tmp/wd",
			want:    "line 5: invalid character '/' looking for beginning of value",
		},
		{
			name:    "relative_workdir_substring_of_placeholder_leaves_word_intact",
			msg:     "read x: is a directory",
			workDir: "dir",
			want:    "read x: is a directory",
		},
		{
			name:    "relative_workdir_substring_of_placeholder_replaces_path_without_looping",
			msg:     "open work/a: denied",
			workDir: "work",
			want:    "open <workdir>: denied",
		},
		{
			name:    "relative_workdir_unanchored_substring_preserved",
			msg:     "network unreachable",
			workDir: "work",
			want:    "network unreachable",
		},
		{
			name:    "relative_workdir_exact_placeholder_name_replaces_and_is_idempotent",
			msg:     "open workdir/a: denied",
			workDir: "workdir",
			want:    "open <workdir>: denied",
		},
		{
			name:    "relative_workdir_multiple_occurrences",
			msg:     "copy work/a to work/b: failed",
			workDir: "work",
			want:    "copy <workdir> to <workdir>: failed",
		},
		{
			name:    "workdir_prefix_does_not_match_sibling_dir_name",
			msg:     "open /tmp/wd-other/a.db: denied",
			workDir: "/tmp/wd",
			want:    "open <path>: denied",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan string, 1)
			go func() {
				first := kit.SanitizeParseError(tc.msg, tc.workDir)
				// Also assert idempotency: a second pass (e.g. EmitAllSessionMeta
				// followed by EmitRecord) must never nest placeholders or loop.
				second := kit.SanitizeParseError(first, tc.workDir)
				if second != first {
					done <- fmt.Sprintf("NOT_IDEMPOTENT: first=%q second=%q", first, second)
					return
				}
				done <- first
			}()
			select {
			case got := <-done:
				if got != tc.want {
					t.Fatalf("SanitizeParseError(%q, %q) = %q, want %q", tc.msg, tc.workDir, got, tc.want)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("SanitizeParseError(%q, %q) timed out (possible infinite loop)", tc.msg, tc.workDir)
			}
		})
	}
}

func TestEmitter_SanitizesParseErrorBeforeTruncation(t *testing.T) {
	// A >256-rune error containing two different WorkDir lengths must produce
	// byte-identical session_meta lines because WorkDir is stripped BEFORE
	// truncating first_error to MaxParseErrorFirstErrorRunes (256).
	detail := strings.Repeat("d", 300)
	runWithWorkDir := func(workDir string) []byte {
		var metaLine []byte
		em, err := kit.NewEmitter(kit.Config{
			Harness:       "claude",
			ParserVersion: "claude-1",
			AgentName:     "claude-code",
			WorkDir:       workDir,
		}, func(r convert.Record) error {
			if r.Type == convert.RecordTypeSessionMeta {
				b, err := convert.MarshalRecord(r)
				if err != nil {
					return err
				}
				metaLine = b
			}
			return nil
		})
		if err != nil {
			t.Fatalf("NewEmitter: %v", err)
		}
		sess := em.Sessions().Ensure("s1", ".claude/projects/-w/s1.jsonl", false, "", "")
		sess.RecordParseError("open " + workDir + "/sub-123/snap.db: " + detail)
		if err := em.EmitAllSessionMeta("2.1.0", nil); err != nil {
			t.Fatalf("EmitAllSessionMeta: %v", err)
		}
		return metaLine
	}

	shortLine := runWithWorkDir("/tmp/w")
	longLine := runWithWorkDir("/tmp/very-long-per-run-workdir-prefix-0123456789abcdef0123456789")
	if string(shortLine) != string(longLine) {
		t.Fatalf("session_meta diverged across WorkDirs:\nshort: %s\nlong:  %s", shortLine, longLine)
	}
	if strings.Contains(string(shortLine), "/tmp/") {
		t.Fatalf("session_meta leaked WorkDir path: %s", shortLine)
	}
	var shortDecoded struct {
		Stats struct {
			ParseError struct {
				FirstError string `json:"first_error"`
			} `json:"parse_error"`
		} `json:"stats"`
	}
	if err := json.Unmarshal(shortLine, &shortDecoded); err != nil {
		t.Fatalf("unmarshal shortLine: %v", err)
	}
	if !strings.Contains(shortDecoded.Stats.ParseError.FirstError, "<workdir>") {
		t.Fatalf("expected <workdir> placeholder in first_error, got %q", shortDecoded.Stats.ParseError.FirstError)
	}

	// Direct EmitSessionMeta must also sanitize before truncation without
	// mutating the caller's Stats map.
	var directLine []byte
	em, err := kit.NewEmitter(kit.Config{
		Harness:       "claude",
		ParserVersion: "claude-1",
		AgentName:     "claude-code",
		WorkDir:       "/tmp/direct-wd",
	}, func(r convert.Record) error {
		b, err := convert.MarshalRecord(r)
		if err != nil {
			return err
		}
		directLine = b
		return nil
	})
	if err != nil {
		t.Fatalf("NewEmitter: %v", err)
	}
	origFirstErr := "failed reading /tmp/direct-wd/a.db and /var/tmp/other/b.db: " + detail
	origPE := map[string]any{"count": 1, "first_error": origFirstErr}
	origStats := map[string]any{"parse_error": origPE}
	if err := em.EmitSessionMeta(&convert.SessionMeta{
		SessionID:          "s-direct",
		NativeRelativePath: ".claude/projects/-w/s-direct.jsonl",
		Agent:              atifv18.Agent{Name: "claude-code", Version: "2.1.0"},
		Stats:              origStats,
	}); err != nil {
		t.Fatalf("EmitSessionMeta: %v", err)
	}
	if origPE["first_error"] != origFirstErr {
		t.Fatalf("EmitSessionMeta mutated caller's parse_error map")
	}
	if strings.Contains(string(directLine), "/tmp/direct-wd") || strings.Contains(string(directLine), "/var/tmp/other") {
		t.Fatalf("direct EmitSessionMeta leaked path: %s", directLine)
	}
	var directDecoded struct {
		Stats struct {
			ParseError struct {
				FirstError string `json:"first_error"`
			} `json:"parse_error"`
		} `json:"stats"`
	}
	if err := json.Unmarshal(directLine, &directDecoded); err != nil {
		t.Fatalf("unmarshal directLine: %v", err)
	}
	fe := directDecoded.Stats.ParseError.FirstError
	if !strings.Contains(fe, "<workdir>") || !strings.Contains(fe, "<path>") {
		t.Fatalf("expected <workdir> and <path> in direct first_error, got %q", fe)
	}
}
