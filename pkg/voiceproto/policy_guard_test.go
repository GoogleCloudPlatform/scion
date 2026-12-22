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
	"context"
	"strings"
	"testing"
)

func TestIsAllowedDirectClarification_SameNameReporters(t *testing.T) {
	dir := []DirectoryAgent{
		{AgentID: "reporter-alpha", Project: "alpha", DisplayName: "Reporter", Role: "reporter", Allowed: true},
		{AgentID: "reporter-beta", Project: "beta", DisplayName: "Reporter", Role: "reporter", Allowed: true},
	}

	allowed := []string{
		"Which reporter should I ask, Alpha or Beta?",
		"Do you mean the reporter in Alpha or the reporter in Beta?",
		"Would you like me to message the reporter in Alpha or the reporter in Beta?",
		"Do you want me to send that to Reporter in Alpha or Reporter in Beta?",
		"Should I ask the Alpha or Beta reporter?",
		"Should I ask the reporter in Alpha or Beta?",
		"Which project did you mean: Alpha or Beta?",
		"Reporter in Alpha or Reporter in Beta?",
		"Alpha or Beta?",
	}
	for _, q := range allowed {
		if !IsAllowedDirectClarification(q, dir) {
			t.Errorf("expected ALLOW for %q, got REJECT", q)
		}
	}

	rejected := []string{
		// Invented third choice.
		"Did you mean Alpha, Beta, or Gamma?",
		"Which reporter should I ask, Alpha, Beta, or Gamma?",
		"Do you mean the reporter in Alpha or the reporter in Gamma?",
		// False action/send/delivery claims.
		"I sent it to Alpha — did you mean Beta?",
		"I already sent it to Alpha, or did you mean Beta?",
		"I messaged Reporter in Alpha, should I ask Beta?",
		"Sending it to Alpha or Beta?",
		"Message delivered to Alpha or Beta?",
		"It was queued for Alpha or Beta?",
		// Ungrounded shared noun in "Which <noun> ..." stem even with valid alternatives.
		"Which wizard should I ask, Reporter in Alpha or Reporter in Beta?",
		"Which unknown target should I contact, Alpha or Beta?",
		// Multi-sentence / internal delimiters.
		"There are two reporters. Did you mean Alpha or Beta?",
		"I sent it to Alpha. Did you mean Beta?",
		"Did you mean Alpha? Or Beta?",
		// Not a question.
		"Which reporter should I ask, Alpha or Beta.",
	}
	for _, q := range rejected {
		if IsAllowedDirectClarification(q, dir) {
			t.Errorf("expected REJECT for %q, got ALLOW", q)
		}
	}
}

func TestIsAllowedDirectClarification_UnpairedAgentProjectRejected(t *testing.T) {
	// Reporter exists ONLY in Alpha; Beta has ONLY Designer.
	dir := []DirectoryAgent{
		{AgentID: "reporter-alpha", Project: "alpha", DisplayName: "Reporter", Role: "reporter", Allowed: true},
		{AgentID: "designer-beta", Project: "beta", DisplayName: "Designer", Role: "designer", Allowed: true},
	}

	rejected := []string{
		"Reporter in Alpha or Reporter in Beta?",
		"Do you mean the reporter in Alpha or the reporter in Beta?",
		"Which reporter should I ask, Alpha or Beta?",
		"Should I ask the Alpha or Beta reporter?",
		"Should I ask the reporter in Alpha or Beta?",
		"Designer in Alpha or Designer in Beta?",
		"Which designer should I ask, Alpha or Beta?",
	}
	for _, q := range rejected {
		if IsAllowedDirectClarification(q, dir) {
			t.Errorf("expected REJECT for unpaired (agent, project) %q, got ALLOW", q)
		}
	}

	// Properly paired alternatives across the two distinct entries are allowed.
	allowed := []string{
		"Reporter in Alpha or Designer in Beta?",
		"Do you mean the reporter in Alpha or the designer in Beta?",
		"Which project did you mean: Alpha or Beta?",
	}
	for _, q := range allowed {
		if !IsAllowedDirectClarification(q, dir) {
			t.Errorf("expected ALLOW for properly paired %q, got REJECT", q)
		}
	}
}

func TestCanonicalReceiptText_SpeakableLabelsNoOpaqueIDs(t *testing.T) {
	t.Run("same_display_name_across_projects", func(t *testing.T) {
		got := CanonicalReceiptText(ToolResultMessage{
			Outcome: ToolOutcomeAmbiguous,
			Candidates: []RecipientCandidate{
				{AgentID: "reporter-alpha", Project: "alpha", DisplayName: "Reporter"},
				{AgentID: "reporter-beta", Project: "beta", DisplayName: "Reporter"},
			},
		})
		if got != "Which Reporter did you mean: alpha or beta?" {
			t.Fatalf("got %q, want %q", got, "Which Reporter did you mean: alpha or beta?")
		}
	})

	t.Run("opaque_uuids_never_read_aloud", func(t *testing.T) {
		uuid1 := "550e8400-e29b-41d4-a716-446655440000"
		uuid2 := "6ba7b810-9dad-11d1-80b4-00c04fd430c8"
		got := CanonicalReceiptText(ToolResultMessage{
			Outcome: ToolOutcomeAmbiguous,
			Candidates: []RecipientCandidate{
				{AgentID: uuid1, Project: "alpha"},
				{AgentID: uuid2, Project: "beta"},
			},
		})
		if strings.Contains(got, uuid1) || strings.Contains(got, uuid2) {
			t.Fatalf("opaque UUID leaked into spoken fallback: %q", got)
		}
		if got != "Which project did you mean: alpha or beta?" {
			t.Fatalf("got %q, want %q", got, "Which project did you mean: alpha or beta?")
		}
	})

	t.Run("distinct_speakable_ids_preserved", func(t *testing.T) {
		got := CanonicalReceiptText(ToolResultMessage{
			Outcome: ToolOutcomeAmbiguous,
			Candidates: []RecipientCandidate{
				{AgentID: "build-red", Project: "red"},
				{AgentID: "build-blue", Project: "blue"},
			},
		})
		if got != "Which agent should I contact: build-red (red) or build-blue (blue)?" {
			t.Fatalf("got %q", got)
		}
	})
}

func TestAmbiguousTranscriptFallback_SeparatesWithdrawalFromAmbiguity(t *testing.T) {
	dir := []DirectoryAgent{
		{AgentID: "reporter-alpha", Project: "alpha", DisplayName: "Reporter", Role: "reporter", Allowed: true},
		{AgentID: "reporter-beta", Project: "beta", DisplayName: "Reporter", Role: "reporter", Allowed: true},
	}

	// Audio-only turns (empty transcript) MUST always fail closed.
	if got := AmbiguousTranscriptFallback("", dir); got != "" {
		t.Fatalf("empty transcript produced fallback %q, want empty", got)
	}

	// Withdrawal (#12459) MUST NOT emit an ambiguity clarification fallback (#12460).
	for _, w := range []string{
		"Never mind, don't send that to the reporter",
		"Cancel the reporter message",
		"Forget it, reporter",
		"Scratch that",
	} {
		if got := AmbiguousTranscriptFallback(w, dir); got != "" {
			t.Errorf("withdrawal %q produced fallback %q, want empty", w, got)
		}
	}

	// Unambiguous verified text turn specifying project MUST NOT emit fallback.
	if got := AmbiguousTranscriptFallback("Ask the reporter in Beta if the report is ready", dir); got != "" {
		t.Fatalf("unambiguous turn produced fallback %q, want empty", got)
	}

	// Ambiguous verified text turn emits speakable fallback.
	got := AmbiguousTranscriptFallback("Ask the reporter if the report is ready", dir)
	if got != "Which Reporter did you mean: alpha or beta?" {
		t.Fatalf("ambiguous verified turn fallback = %q, want %q", got, "Which Reporter did you mean: alpha or beta?")
	}
}

func TestSimDispatcher_MatchAgents_DisplayNameParity(t *testing.T) {
	disp := NewSimDispatcher([]DirectoryAgent{
		{AgentID: "a-001", Project: "alpha", DisplayName: "Reporter", Allowed: true},
		{AgentID: "a-002", Project: "beta", DisplayName: "Reporter", Allowed: true},
	})

	// DisplayName + ProjectHint resolves uniquely.
	rec, err := disp.Dispatch(context.Background(), DispatchRequest{
		RequestID:   "req_1",
		TargetHint:  "Reporter",
		ProjectHint: "Beta",
		Body:        "status?",
	})
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if rec.Outcome != ToolOutcomeAccepted || rec.Recipient != "a-002" || rec.Project != "beta" {
		t.Fatalf("got %+v, want accepted a-002/beta", rec)
	}

	// DisplayName without ProjectHint returns Ambiguous with both candidates.
	amb, err := disp.Dispatch(context.Background(), DispatchRequest{
		RequestID:  "req_2",
		TargetHint: "Reporter",
		Body:       "status?",
	})
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if amb.Outcome != ToolOutcomeAmbiguous || len(amb.Candidates) != 2 {
		t.Fatalf("got %+v, want ambiguous with 2 candidates", amb)
	}
}
