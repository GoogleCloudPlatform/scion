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

package recall

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestToolSchemaAndParseArgs_S3Kinds(t *testing.T) {
	raw, err := json.Marshal(ToolSchema())
	if err != nil {
		t.Fatalf("marshal ToolSchema: %v", err)
	}
	s := string(raw)
	for _, kind := range []string{`"replies"`, `"sent"`, `"agent_status"`, `"projects"`} {
		if !strings.Contains(s, kind) {
			t.Fatalf("ToolSchema missing kind %s: %s", kind, s)
		}
	}

	parsed, err := ParseArgs(map[string]any{
		"facts": []any{
			map[string]any{"kind": "sent", "target_hint": "designer", "project_hint": "alpha", "limit": float64(2)},
			map[string]any{"kind": "agent_status", "target_hint": "designer"},
		},
	})
	if err != nil {
		t.Fatalf("ParseArgs valid S3 kinds: %v", err)
	}
	if len(parsed.Facts) != 2 || parsed.Facts[0].Kind != KindSent || parsed.Facts[0].Limit != 2 ||
		parsed.Facts[1].Kind != KindAgentStatus || parsed.Facts[1].Limit != DefaultFactLimit {
		t.Fatalf("parsed = %+v", parsed)
	}
	for _, fr := range parsed.Facts {
		if err := fr.Validate(); err != nil {
			t.Fatalf("Validate(%+v): %v", fr, err)
		}
	}

	// Forged hints with invalid characters or over-limit values are rejected.
	for _, bad := range []map[string]any{
		{"facts": []any{map[string]any{"kind": "sent", "target_hint": "designer;drop"}}},
		{"facts": []any{map[string]any{"kind": "agent_status", "target_hint": strings.Repeat("a", MaxHintLen+1)}}},
		{"facts": []any{map[string]any{"kind": "sent", "limit": float64(MaxFactLimit + 1)}}},
		{"facts": []any{map[string]any{"kind": "agent_status", "limit": float64(0)}}},
	} {
		if _, err := ParseArgs(bad); err == nil {
			t.Fatalf("ParseArgs(%v) should fail", bad)
		}
	}
}

func TestModelPayload_SentAndLifecycleHideHubIDs(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	facts := Facts{
		Status: StatusOK,
		AsOf:   now,
		Facts: []Fact{
			{
				Ref: "f1", Kind: FactSent, Speaker: "you", Recipient: "designer", Project: "alpha",
				RecordedAt: now.Add(-10 * time.Minute), QuotedText: "Please check by three.",
				Mentions: []string{"by three"}, Delivery: DeliverySent,
				MessageID: "secret-msg-id", AgentID: "secret-agent-id", RequestID: "secret-req-id",
			},
			{
				Ref: "f2", Kind: FactLifecycle, Speaker: "designer", Project: "alpha",
				RecordedAt: now.Add(-2 * time.Minute),
				Lifecycle: &Lifecycle{
					Phase: "running", Activity: "completed", ObservedAt: now.Add(-2 * time.Minute),
					Stale: false, Note: "marked completed in the Hub; this says nothing about whether any report or task is finished",
				},
				AgentID: "secret-agent-id",
			},
		},
		KnownNames: []string{"designer", "alpha", "secret-other-agent"},
	}

	raw, err := json.Marshal(facts.ModelPayload())
	if err != nil {
		t.Fatalf("marshal ModelPayload: %v", err)
	}
	s := string(raw)
	for _, banned := range []string{"secret-msg-id", "secret-agent-id", "secret-req-id", "recorded_at", "known_names", "secret-other-agent"} {
		if strings.Contains(s, banned) {
			t.Fatalf("ModelPayload leaks %q: %s", banned, s)
		}
	}
	for _, want := range []string{`"kind":"sent"`, `"delivery":"sent"`, `"data":true`, `"kind":"lifecycle"`, `"phase":"running"`, `"activity":"completed"`, `marked completed in the Hub`} {
		if !strings.Contains(s, want) {
			t.Fatalf("ModelPayload missing %s: %s", want, s)
		}
	}
}

func TestValidateGrounded_LifecycleV4AndCompletedWording(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	mkLifecycle := func(phase, activity string, stale bool) Facts {
		return Facts{
			Status: StatusOK,
			AsOf:   now,
			Facts: []Fact{{
				Ref: "f1", Kind: FactLifecycle, Speaker: "designer", Project: "alpha",
				Lifecycle: &Lifecycle{Phase: phase, Activity: activity, ObservedAt: now, Stale: stale},
			}},
			KnownNames: []string{"designer", "alpha", "builder"},
		}
	}

	cases := []struct {
		name   string
		facts  Facts
		answer string
		wantOK bool
		wantV4 bool
		wantV3 bool
	}{
		{
			name:   "fresh running working passes",
			facts:  mkLifecycle("running", "working", false),
			answer: "The designer is running and working.",
			wantOK: true,
		},
		{
			name:   "fresh running with offer passes",
			facts:  mkLifecycle("running", "working", false),
			answer: "The designer is running. Want me to check with them?",
			wantOK: true,
		},
		{
			name:   "mismatched phase rejected V4",
			facts:  mkLifecycle("running", "working", false),
			answer: "The designer is stopped.",
			wantOK: false, wantV4: true,
		},
		{
			name:   "stale without time anchor rejected V4",
			facts:  mkLifecycle("running", "working", true),
			answer: "The designer is running.",
			wantOK: false, wantV4: true,
		},
		{
			name:   "stale with as of passes",
			facts:  mkLifecycle("running", "working", true),
			answer: "As of the last check, the designer is running.",
			wantOK: true,
		},
		{
			name:   "stale with last seen passes",
			facts:  mkLifecycle("running", "offline", true),
			answer: "The designer was last seen offline.",
			wantOK: true,
		},
		{
			name:   "activity completed canonical wording passes",
			facts:  mkLifecycle("running", "completed", false),
			answer: "The designer is marked completed in the Hub.",
			wantOK: true,
		},
		{
			name:   "activity completed stale canonical wording with anchor passes",
			facts:  mkLifecycle("running", "completed", true),
			answer: "As of the last check, the designer is marked completed in the Hub.",
			wantOK: true,
		},
		{
			name:   "activity completed must never say finished the report",
			facts:  mkLifecycle("running", "completed", false),
			answer: "The designer finished the report.",
			wantOK: false, wantV3: true,
		},
		{
			name:   "activity completed must never say done",
			facts:  mkLifecycle("running", "completed", false),
			answer: "The designer is done.",
			wantOK: false, wantV3: true,
		},
		{
			name:   "activity completed standalone completed rejected",
			facts:  mkLifecycle("running", "completed", false),
			answer: "The designer completed the report.",
			wantOK: false, wantV4: true,
		},
		{
			name:   "other agent name rejected V2",
			facts:  mkLifecycle("running", "working", false),
			answer: "The designer and builder are running.",
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vs := ValidateGrounded(tc.answer, tc.facts, GroundingContext{})
			if tc.wantOK && len(vs) > 0 {
				t.Fatalf("expected pass, got violations: %v", vs)
			}
			if !tc.wantOK && len(vs) == 0 {
				t.Fatalf("expected violation for %q, got pass", tc.answer)
			}
			if tc.wantV4 && !hasRule(vs, "V4") {
				t.Fatalf("expected V4 violation, got %v", vs)
			}
			if tc.wantV3 && !hasRule(vs, "V3") {
				t.Fatalf("expected V3 violation, got %v", vs)
			}
		})
	}
}

func TestValidateGrounded_SentDeliveryStates(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	mkSent := func(body string, delivery DeliveryState) Facts {
		return Facts{
			Status: StatusOK,
			AsOf:   now,
			Facts: []Fact{{
				Ref: "f1", Kind: FactSent, Speaker: "you", Recipient: "designer", Project: "alpha",
				RecordedAt: now.Add(-5 * time.Minute), QuotedText: body, Delivery: delivery,
			}},
			KnownNames: []string{"designer", "alpha", "ops-admin"},
		}
	}

	cases := []struct {
		name   string
		facts  Facts
		answer string
		wantOK bool
	}{
		{
			name:   "verbatim sent quote passes",
			facts:  mkSent("Check the build logs.", DeliverySent),
			answer: "You asked designer: Check the build logs.",
			wantOK: true,
		},
		{
			name:   "paraphrased sent rejected",
			facts:  mkSent("Check the build logs.", DeliverySent),
			answer: "You asked designer to look at logs.",
			wantOK: false,
		},
		{
			name:   "failed send mentioning failed passes",
			facts:  mkSent("Check the build logs.", DeliveryFailed),
			answer: "You asked designer: Check the build logs. It failed.",
			wantOK: true,
		},
		{
			name:   "failed send omitting failure rejected",
			facts:  mkSent("Check the build logs.", DeliveryFailed),
			answer: "You asked designer: Check the build logs.",
			wantOK: false,
		},
		{
			name:   "pending send mentioning pending passes",
			facts:  mkSent("Check the build logs.", DeliveryPending),
			answer: "Your message to designer is pending.",
			wantOK: true,
		},
		{
			name:   "unknown_no_receipt expressing unconfirmed passes",
			facts:  mkSent("Check the build logs.", DeliveryUnknownNoReceipt),
			answer: "I tried to message designer but never got confirmation, so I can't say it was sent.",
			wantOK: true,
		},
		{
			name:   "unknown_no_receipt claiming sent rejected",
			facts:  mkSent("Check the build logs.", DeliveryUnknownNoReceipt),
			answer: "You asked designer: Check the build logs.",
			wantOK: false,
		},
		{
			name:   "lifecycle word on sent fact rejected V4",
			facts:  mkSent("Check the build logs.", DeliverySent),
			answer: "The designer is running.",
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vs := ValidateGrounded(tc.answer, tc.facts, GroundingContext{})
			if tc.wantOK && len(vs) > 0 {
				t.Fatalf("expected pass, got %v", vs)
			}
			if !tc.wantOK && len(vs) == 0 {
				t.Fatalf("expected violation for %q, got pass", tc.answer)
			}
		})
	}
}

func hasRule(vs []Violation, rule string) bool {
	for _, v := range vs {
		if v.Rule == rule {
			return true
		}
	}
	return false
}
