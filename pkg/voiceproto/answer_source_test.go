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

package voiceproto

import (
	"os"
	"strings"
	"testing"
	"time"
)

func validAnswerSource() AnswerSourceMessage {
	at := time.Date(2026, 12, 22, 22, 10, 0, 0, time.UTC)
	return AnswerSourceMessage{
		V: ProtocolVersion, Type: TypeAnswerSource, Epoch: 1, UtteranceID: "u1",
		State: AnswerSourceVerified, AnswerKind: AnswerKindRecall, AsOf: at,
		Sources: []AnswerSource{{
			Ref: "s1", Kind: SourceKindReply, Label: "Designer · Alpha",
			RecordedAt: at, Mentions: []string{"by three"}, Heard: HeardPlayed, VerifiedLink: true,
			CardRef: &SourceCardRef{MessageID: "m1", Kind: SourceKindReply},
		}},
	}
}

func TestAnswerSourceFixtureDecodes(t *testing.T) {
	raw, err := os.ReadFile("examples/23_answer_source_verified.json")
	if err != nil {
		t.Fatal(err)
	}
	msg, err := UnmarshalMessage(raw)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	m, ok := msg.(AnswerSourceMessage)
	if !ok {
		t.Fatalf("decoded %T, want AnswerSourceMessage", msg)
	}
	if m.State != AnswerSourceVerified || len(m.Sources) != 1 {
		t.Fatalf("unexpected decode: %+v", m)
	}
	s := m.Sources[0]
	if s.Mentions[0] != "by three" || s.RecordedAt.Format(time.RFC3339) != "2026-12-22T22:10:00Z" || !s.VerifiedLink {
		t.Fatalf("source fields lost: %+v", s)
	}
	if m.AskUpdate == nil || m.AskUpdate.Label != "Designer · Alpha" {
		t.Fatalf("ask_update lost: %+v", m.AskUpdate)
	}
}

func TestAnswerSourceValidate(t *testing.T) {
	if err := validAnswerSource().Validate(); err != nil {
		t.Fatalf("valid message rejected: %v", err)
	}
	cases := map[string]func(*AnswerSourceMessage){
		"zero epoch":            func(m *AnswerSourceMessage) { m.Epoch = 0 },
		"missing utterance":     func(m *AnswerSourceMessage) { m.UtteranceID = "" },
		"bad state":             func(m *AnswerSourceMessage) { m.State = "done" },
		"bad kind":              func(m *AnswerSourceMessage) { m.AnswerKind = "other" },
		"terminal without asof": func(m *AnswerSourceMessage) { m.AsOf = time.Time{} },
		"access_changed leaks sources": func(m *AnswerSourceMessage) {
			m.State = AnswerSourceAccessChanged
		},
		"timeout leaks sources": func(m *AnswerSourceMessage) { m.State = AnswerSourceLookupTimeout },
		"checking with sources": func(m *AnswerSourceMessage) { m.State = AnswerSourceChecking },
		"too many sources": func(m *AnswerSourceMessage) {
			for i := 0; i < MaxAnswerSources; i++ {
				s := m.Sources[0]
				s.Ref = "x" + strings.Repeat("a", i+1)
				m.Sources = append(m.Sources, s)
			}
		},
		"duplicate ref":     func(m *AnswerSourceMessage) { m.Sources = append(m.Sources, m.Sources[0]) },
		"unknown source":    func(m *AnswerSourceMessage) { m.Sources[0].Kind = "web" },
		"reply no time":     func(m *AnswerSourceMessage) { m.Sources[0].RecordedAt = time.Time{} },
		"delivery on reply": func(m *AnswerSourceMessage) { m.Sources[0].Delivery = DeliverySent },
		"bad heard":         func(m *AnswerSourceMessage) { m.Sources[0].Heard = "maybe" },
		"lifecycle missing": func(m *AnswerSourceMessage) { m.Sources[0].Kind = SourceKindLifecycle },
		"long mention": func(m *AnswerSourceMessage) {
			m.Sources[0].Mentions = []string{strings.Repeat("a", MaxSourceMentionLen+1)}
		},
		"card_ref bad kind": func(m *AnswerSourceMessage) { m.Sources[0].CardRef.Kind = SourceKindLifecycle },
		"ask while checking": func(m *AnswerSourceMessage) {
			m.State = AnswerSourceChecking
			m.Sources = nil
			m.AskUpdate = &AnswerAskUpdate{ActionID: "a", Label: "x"}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			m := validAnswerSource()
			m.Sources = append([]AnswerSource(nil), m.Sources...)
			cp := *m.Sources[0].CardRef
			m.Sources[0].CardRef = &cp
			mutate(&m)
			if err := m.Validate(); err == nil {
				t.Fatalf("expected validation error")
			}
			if _, err := MarshalMessage(m); err == nil {
				t.Fatalf("MarshalMessage accepted invalid message")
			}
		})
	}
}

func TestAnswerSourceRejectsUnknownFields(t *testing.T) {
	raw := `{"v":1,"type":"answer.source","epoch":1,"utterance_id":"u","state":"checking","tool_call_id":"x"}`
	if _, err := UnmarshalMessage([]byte(raw)); err == nil {
		t.Fatal("unknown field accepted")
	}
}

func TestAnswerSourceAssistantAndHubKinds(t *testing.T) {
	at := time.Date(2026, 12, 23, 14, 10, 0, 0, time.UTC)

	assistantMsg := AnswerSourceMessage{
		V:           ProtocolVersion,
		Type:        TypeAnswerSource,
		Epoch:       1,
		UtteranceID: "u_direct_1",
		State:       AnswerSourceVerified,
		AnswerKind:  AnswerKindDirect,
		AsOf:        at,
		Sources: []AnswerSource{{
			Ref:        "a1",
			Kind:       SourceKindAssistant,
			Label:      "Assistant",
			RecordedAt: at,
			CardRef:    &SourceCardRef{SpanID: "cap_0001", Kind: SourceKindAssistant},
		}},
	}
	if err := assistantMsg.Validate(); err != nil {
		t.Fatalf("valid assistant source rejected: %v", err)
	}
	raw, err := MarshalMessage(assistantMsg)
	if err != nil {
		t.Fatalf("marshal assistant source: %v", err)
	}
	decoded, err := UnmarshalMessage(raw)
	if err != nil {
		t.Fatalf("unmarshal assistant source: %v", err)
	}
	got, ok := decoded.(AnswerSourceMessage)
	if !ok {
		t.Fatalf("decoded %T, want AnswerSourceMessage", decoded)
	}
	if got.AnswerKind != AnswerKindDirect || len(got.Sources) != 1 ||
		got.Sources[0].Kind != SourceKindAssistant ||
		got.Sources[0].CardRef == nil || got.Sources[0].CardRef.SpanID != "cap_0001" {
		t.Fatalf("round-trip mismatch: %+v", got)
	}

	hubMsg := AnswerSourceMessage{
		V:           ProtocolVersion,
		Type:        TypeAnswerSource,
		Epoch:       1,
		UtteranceID: "u_proj_1",
		State:       AnswerSourceVerified,
		AnswerKind:  AnswerKindProjects,
		AsOf:        at,
		Sources: []AnswerSource{{
			Ref:        "h1",
			Kind:       SourceKindHub,
			Label:      "Hub",
			RecordedAt: at,
		}},
	}
	if err := hubMsg.Validate(); err != nil {
		t.Fatalf("valid hub source rejected: %v", err)
	}

	badAssistantCardRef := assistantMsg
	badAssistantCardRef.Sources = []AnswerSource{{
		Ref:        "a1",
		Kind:       SourceKindAssistant,
		Label:      "Assistant",
		RecordedAt: at,
		CardRef:    &SourceCardRef{MessageID: "m1", Kind: SourceKindAssistant},
	}}
	if err := badAssistantCardRef.Validate(); err == nil {
		t.Fatal("expected error for assistant card_ref with message_id instead of span_id")
	}

	badReplySpanID := validAnswerSource()
	badReplySpanID.Sources = []AnswerSource{badReplySpanID.Sources[0]}
	badReplySpanID.Sources[0].CardRef = &SourceCardRef{MessageID: "m1", SpanID: "cap_1", Kind: SourceKindReply}
	if err := badReplySpanID.Validate(); err == nil {
		t.Fatal("expected error for reply card_ref with span_id")
	}
}
