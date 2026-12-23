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
	mkLifecycle := func(speaker, phase, activity string, stale bool) Facts {
		return Facts{
			Status: StatusOK,
			AsOf:   now,
			Facts: []Fact{{
				Ref: "f1", Kind: FactLifecycle, Speaker: speaker, Project: "alpha",
				Lifecycle: &Lifecycle{Phase: phase, Activity: activity, ObservedAt: now, Stale: stale},
			}},
			KnownNames: []string{speaker, "alpha", "builder"},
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
			facts:  mkLifecycle("designer", "running", "working", false),
			answer: "The designer is running and working.",
			wantOK: true,
		},
		{
			name:   "fresh running phase only passes",
			facts:  mkLifecycle("designer", "running", "working", false),
			answer: "Designer is running.",
			wantOK: true,
		},
		{
			name:   "fresh running with offer passes",
			facts:  mkLifecycle("designer", "running", "working", false),
			answer: "The designer is running. Want me to check with them?",
			wantOK: true,
		},
		{
			name:   "mismatched phase rejected V4",
			facts:  mkLifecycle("designer", "running", "working", false),
			answer: "The designer is stopped.",
			wantOK: false, wantV4: true,
		},
		{
			name:   "stale without prefix rejected V4",
			facts:  mkLifecycle("designer", "running", "working", true),
			answer: "The designer is running.",
			wantOK: false, wantV4: true,
		},
		{
			name:   "stale speaker name containing ago substring rejected V4",
			facts:  mkLifecycle("chicago", "running", "working", true),
			answer: "chicago is running.",
			wantOK: false, wantV4: true,
		},
		{
			name:   "stale with exact prefix passes",
			facts:  mkLifecycle("designer", "running", "working", true),
			answer: "As of the last check, the designer is running.",
			wantOK: true,
		},
		{
			name:   "stale offline with exact prefix passes",
			facts:  mkLifecycle("designer", "running", "offline", true),
			answer: "As of the last check, the designer is running and offline.",
			wantOK: true,
		},
		{
			name:   "activity completed canonical wording passes",
			facts:  mkLifecycle("designer", "running", "completed", false),
			answer: "The designer is marked completed in the Hub.",
			wantOK: true,
		},
		{
			name:   "activity completed canonical wording with caveat passes",
			facts:  mkLifecycle("designer", "running", "completed", false),
			answer: "Designer is marked completed in the Hub. This says nothing about whether any report or task is finished.",
			wantOK: true,
		},
		{
			name:   "activity completed stale canonical wording with prefix passes",
			facts:  mkLifecycle("designer", "running", "completed", true),
			answer: "As of the last check, the designer is marked completed in the Hub.",
			wantOK: true,
		},
		{
			name:   "activity completed must never say finished the report",
			facts:  mkLifecycle("designer", "running", "completed", false),
			answer: "The designer finished the report.",
			wantOK: false, wantV3: true,
		},
		{
			name:   "activity completed must never say done",
			facts:  mkLifecycle("designer", "running", "completed", false),
			answer: "The designer is done.",
			wantOK: false, wantV3: true,
		},
		{
			name:   "activity completed bare completed rejected V4",
			facts:  mkLifecycle("designer", "running", "completed", false),
			answer: "designer is completed",
			wantOK: false, wantV4: true,
		},
		{
			name:   "activity completed standalone completed rejected V4",
			facts:  mkLifecycle("designer", "running", "completed", false),
			answer: "The designer completed the report.",
			wantOK: false, wantV4: true,
		},
		{
			name:   "free text probe mockups attached rejected V4",
			facts:  mkLifecycle("designer", "running", "working", false),
			answer: "designer is running and the mockups are attached and approved",
			wantOK: false, wantV4: true,
		},
		{
			name:   "free text probe approve PR at 3pm rejected V4",
			facts:  mkLifecycle("designer", "running", "working", false),
			answer: "designer is running. you should approve the pull request at 3pm tomorrow",
			wantOK: false, wantV4: true,
		},
		{
			name:   "other agent name rejected",
			facts:  mkLifecycle("designer", "running", "working", false),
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
			name:   "failed send claiming it was sent rejected",
			facts:  mkSent("Check the build logs.", DeliveryFailed),
			answer: "You asked designer: Check the build logs. It was sent.",
			wantOK: false,
		},
		{
			name:   "failed send omitting failure rejected",
			facts:  mkSent("Check the build logs.", DeliveryFailed),
			answer: "You asked designer: Check the build logs.",
			wantOK: false,
		},
		{
			name:   "pending send concise status passes",
			facts:  mkSent("Check the build logs.", DeliveryPending),
			answer: "Your message to designer is pending.",
			wantOK: true,
		},
		{
			name:   "pending send claiming it was sent rejected",
			facts:  mkSent("Check the build logs.", DeliveryPending),
			answer: "You asked designer: Check the build logs. It was sent.",
			wantOK: false,
		},
		{
			name:   "unknown_no_receipt exact fixed frame passes",
			facts:  mkSent("Check the build logs.", DeliveryUnknownNoReceipt),
			answer: "I tried to message designer but never got confirmation, so I can't say it was sent.",
			wantOK: true,
		},
		{
			name:   "unknown_no_receipt free text probe rejected",
			facts:  mkSent("Check the build logs.", DeliveryUnknownNoReceipt),
			answer: "No confirmation, the designer finished everything and replied it is shipped.",
			wantOK: false,
		},
		{
			name:   "unknown_no_receipt claiming sent rejected",
			facts:  mkSent("Check the build logs.", DeliveryUnknownNoReceipt),
			answer: "You asked designer: Check the build logs.",
			wantOK: false,
		},
		{
			name:   "lifecycle word on sent fact rejected",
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

func TestValidateGrounded_MixedFactCompositionNeverSkipsGuards(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	replyAndLifecycle := Facts{
		Status: StatusOK,
		AsOf:   now,
		Facts: []Fact{
			{Ref: "f1", Kind: FactReply, Speaker: "designer", Project: "alpha", RecordedAt: now, QuotedText: "We have NOT started."},
			{Ref: "f2", Kind: FactLifecycle, Speaker: "designer", Project: "alpha", Lifecycle: &Lifecycle{Phase: "running", Activity: "working", ObservedAt: now}},
		},
		KnownNames: []string{"designer", "alpha"},
	}

	sentAndUnknown := Facts{
		Status: StatusOK,
		AsOf:   now,
		Facts: []Fact{
			{Ref: "f1", Kind: FactSent, Speaker: "you", Recipient: "designer", Project: "alpha", RecordedAt: now, QuotedText: "Deploy now.", Delivery: DeliveryUnknownNoReceipt},
			{Ref: "f2", Kind: FactSent, Speaker: "you", Recipient: "designer", Project: "alpha", RecordedAt: now.Add(-time.Minute), QuotedText: "Check logs.", Delivery: DeliverySent},
		},
		KnownNames: []string{"designer", "alpha"},
	}

	projectsAndLifecycle := Facts{
		Status:   StatusOK,
		AsOf:     now,
		Projects: &ProjectSummary{TotalCount: 5, Names: []string{"alpha", "beta", "gamma", "delta", "epsilon"}},
		Facts: []Fact{
			{Ref: "f1", Kind: FactLifecycle, Speaker: "designer", Project: "alpha", Lifecycle: &Lifecycle{Phase: "running", Activity: "working", ObservedAt: now}},
		},
		KnownNames: []string{"designer", "alpha"},
	}

	cases := []struct {
		name   string
		facts  Facts
		answer string
		wantOK bool
	}{
		{
			name:   "reply+lifecycle fabricated reply claim rejected",
			facts:  replyAndLifecycle,
			answer: "The designer is running. The designer said the report ships at 2pm and is approved.",
			wantOK: false,
		},
		{
			name:   "reply+lifecycle valid composition passes",
			facts:  replyAndLifecycle,
			answer: "The designer is running. The designer said We have NOT started.",
			wantOK: true,
		},
		{
			name:   "mixed unknown+sent quoting unknown as confirmed rejected",
			facts:  sentAndUnknown,
			answer: "You asked designer: Deploy now. It was sent.",
			wantOK: false,
		},
		{
			name:   "mixed unknown+sent omitting unknown coverage rejected",
			facts:  sentAndUnknown,
			answer: "You asked designer: Check logs.",
			wantOK: false,
		},
		{
			name:   "mixed unknown+sent covering both passes",
			facts:  sentAndUnknown,
			answer: "You asked designer: Check logs. I tried to message designer but never got confirmation, so I can't say it was sent.",
			wantOK: true,
		},
		{
			name:   "projects+lifecycle wrong count rejected",
			facts:  projectsAndLifecycle,
			answer: "The designer is running. You have 3 projects.",
			wantOK: false,
		},
		{
			name:   "projects+lifecycle extra free text rejected",
			facts:  projectsAndLifecycle,
			answer: "The designer is running. You have 5 projects. The report is approved.",
			wantOK: false,
		},
		{
			name:   "projects+lifecycle exact composition passes",
			facts:  projectsAndLifecycle,
			answer: "The designer is running. You have 5 projects.",
			wantOK: true,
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

func TestValidateGrounded_MultipleUnknownNoReceiptSameRecipient(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	frameDesigner := "I tried to message designer but never got confirmation, so I can't say it was sent."
	frameBuilder := "I tried to message builder but never got confirmation, so I can't say it was sent."

	oneUnknown := Facts{
		Status: StatusOK,
		AsOf:   now,
		Facts: []Fact{
			{Ref: "f1", Kind: FactSent, Speaker: "you", Recipient: "designer", Project: "alpha", RecordedAt: now, QuotedText: "First ping.", Delivery: DeliveryUnknownNoReceipt},
		},
		KnownNames: []string{"designer", "alpha"},
	}

	mixedProjectsAndOneUnknown := Facts{
		Status:   StatusOK,
		AsOf:     now,
		Projects: &ProjectSummary{TotalCount: 2, Names: []string{"alpha", "beta"}},
		Facts: []Fact{
			{Ref: "f1", Kind: FactSent, Speaker: "you", Recipient: "designer", Project: "alpha", RecordedAt: now, QuotedText: "First ping.", Delivery: DeliveryUnknownNoReceipt},
		},
		KnownNames: []string{"designer", "alpha", "beta"},
	}

	twoUnknown := Facts{
		Status: StatusOK,
		AsOf:   now,
		Facts: []Fact{
			{Ref: "f1", Kind: FactSent, Speaker: "you", Recipient: "designer", Project: "alpha", RecordedAt: now, QuotedText: "First ping.", Delivery: DeliveryUnknownNoReceipt},
			{Ref: "f2", Kind: FactSent, Speaker: "you", Recipient: "designer", Project: "alpha", RecordedAt: now.Add(-time.Minute), QuotedText: "Second ping.", Delivery: DeliveryUnknownNoReceipt},
		},
		KnownNames: []string{"designer", "alpha"},
	}

	threeUnknown := Facts{
		Status: StatusOK,
		AsOf:   now,
		Facts: []Fact{
			{Ref: "f1", Kind: FactSent, Speaker: "you", Recipient: "designer", Project: "alpha", RecordedAt: now, QuotedText: "First ping.", Delivery: DeliveryUnknownNoReceipt},
			{Ref: "f2", Kind: FactSent, Speaker: "you", Recipient: "designer", Project: "alpha", RecordedAt: now.Add(-time.Minute), QuotedText: "Second ping.", Delivery: DeliveryUnknownNoReceipt},
			{Ref: "f3", Kind: FactSent, Speaker: "you", Recipient: "designer", Project: "alpha", RecordedAt: now.Add(-2 * time.Minute), QuotedText: "Third ping.", Delivery: DeliveryUnknownNoReceipt},
		},
		KnownNames: []string{"designer", "alpha"},
	}

	twoDesignerOneBuilder := Facts{
		Status: StatusOK,
		AsOf:   now,
		Facts: []Fact{
			{Ref: "f1", Kind: FactSent, Speaker: "you", Recipient: "designer", Project: "alpha", RecordedAt: now, QuotedText: "First ping.", Delivery: DeliveryUnknownNoReceipt},
			{Ref: "f2", Kind: FactSent, Speaker: "you", Recipient: "builder", Project: "alpha", RecordedAt: now.Add(-time.Minute), QuotedText: "Build ping.", Delivery: DeliveryUnknownNoReceipt},
			{Ref: "f3", Kind: FactSent, Speaker: "you", Recipient: "designer", Project: "alpha", RecordedAt: now.Add(-2 * time.Minute), QuotedText: "Second ping.", Delivery: DeliveryUnknownNoReceipt},
		},
		KnownNames: []string{"designer", "builder", "alpha"},
	}

	mixedProjectsAndTwoUnknown := Facts{
		Status:   StatusOK,
		AsOf:     now,
		Projects: &ProjectSummary{TotalCount: 2, Names: []string{"alpha", "beta"}},
		Facts: []Fact{
			{Ref: "f1", Kind: FactSent, Speaker: "you", Recipient: "designer", Project: "alpha", RecordedAt: now, QuotedText: "First ping.", Delivery: DeliveryUnknownNoReceipt},
			{Ref: "f2", Kind: FactSent, Speaker: "you", Recipient: "designer", Project: "alpha", RecordedAt: now.Add(-time.Minute), QuotedText: "Second ping.", Delivery: DeliveryUnknownNoReceipt},
		},
		KnownNames: []string{"designer", "alpha", "beta"},
	}

	cases := []struct {
		name   string
		facts  Facts
		answer string
		wantOK bool
	}{
		{
			name:   "one unknown two duplicate frames rejected",
			facts:  oneUnknown,
			answer: frameDesigner + " " + frameDesigner,
			wantOK: false,
		},
		{
			name:   "mixed projects and one unknown two duplicate frames rejected",
			facts:  mixedProjectsAndOneUnknown,
			answer: frameDesigner + " " + frameDesigner + " You have 2 projects.",
			wantOK: false,
		},
		{
			name:   "two unknown same recipient two frames passes",
			facts:  twoUnknown,
			answer: frameDesigner + " " + frameDesigner,
			wantOK: true,
		},
		{
			name:   "three unknown same recipient three frames passes",
			facts:  threeUnknown,
			answer: frameDesigner + " " + frameDesigner + " " + frameDesigner,
			wantOK: true,
		},
		{
			name:   "two unknown same recipient only one frame rejected",
			facts:  twoUnknown,
			answer: frameDesigner,
			wantOK: false,
		},
		{
			name:   "three unknown same recipient only two frames rejected",
			facts:  threeUnknown,
			answer: frameDesigner + " " + frameDesigner,
			wantOK: false,
		},
		{
			name:   "two unknown same recipient three frames rejected",
			facts:  twoUnknown,
			answer: frameDesigner + " " + frameDesigner + " " + frameDesigner,
			wantOK: false,
		},
		{
			name:   "two unknown same recipient with extra free text rejected",
			facts:  twoUnknown,
			answer: frameDesigner + " " + frameDesigner + " Both were delivered.",
			wantOK: false,
		},
		{
			name:   "interleaved recipients exact coverage passes",
			facts:  twoDesignerOneBuilder,
			answer: frameDesigner + " " + frameBuilder + " " + frameDesigner,
			wantOK: true,
		},
		{
			name:   "interleaved recipients missing second designer rejected",
			facts:  twoDesignerOneBuilder,
			answer: frameDesigner + " " + frameBuilder,
			wantOK: false,
		},
		{
			name:   "mixed projects and two unknown same recipient two frames passes",
			facts:  mixedProjectsAndTwoUnknown,
			answer: frameDesigner + " " + frameDesigner + " You have 2 projects.",
			wantOK: true,
		},
		{
			name:   "mixed projects and two unknown same recipient only one frame rejected",
			facts:  mixedProjectsAndTwoUnknown,
			answer: frameDesigner + " You have 2 projects.",
			wantOK: false,
		},
		{
			name:   "mixed projects and two unknown same recipient three frames rejected",
			facts:  mixedProjectsAndTwoUnknown,
			answer: frameDesigner + " " + frameDesigner + " " + frameDesigner + " You have 2 projects.",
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
