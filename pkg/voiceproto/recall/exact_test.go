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
	"testing"
	"time"
)

func TestClassifyReadIntent(t *testing.T) {
	cases := []struct {
		name      string
		utterance string
		want      ReadIntent
	}{
		// Explicit wording requests -> ReadIntentExact.
		{"what did they say exactly", "What did they say exactly?", ReadIntentExact},
		{"tell me what they said", "Tell me what they said", ReadIntentExact},
		{"tell me what agent said", "tell me what build-red said", ReadIntentExact},
		{"read it all", "Read it all.", ReadIntentExact},
		{"read the whole thing", "read the whole thing", ReadIntentExact},
		{"read the full reply", "read the full reply from build-red", ReadIntentExact},
		{"word for word", "give it to me word for word", ReadIntentExact},
		{"verbatim", "repeat that verbatim", ReadIntentExact},
		{"exact wording", "give me the exact wording", ReadIntentExact},
		{"what exactly did they say", "what exactly did they say", ReadIntentExact},
		{"what exactly did holly say on the poll", "What exactly did Holly say on the poll?", ReadIntentExact},
		{"what specifically did holly say on the poll", "What specifically did Holly say on the poll?", ReadIntentExact},
		{"exactly what they wrote", "what is exactly what they wrote?", ReadIntentExact},
		{"dont summarize read it all", "don't summarize, read it all", ReadIntentExact},
		{"do not summarize read it all", "do not summarize, read it all", ReadIntentExact},
		{"no summary exact wording", "no summary, give me the exact wording", ReadIntentExact},

		// Explicit summary overrides -> ReadIntentSummary (ALWAYS beat exact).
		{"tell me what they said in a nutshell", "Tell me what they said in a nutshell.", ReadIntentSummary},
		{"tell me what they said in short", "Tell me what they said in short", ReadIntentSummary},
		{"tell me what they said keep it short", "Tell me what they said, but keep it short", ReadIntentSummary},
		{"summarize what they said", "Summarize what they said", ReadIntentSummary},
		{"recap of last three events", "Give me a recap of the last three events.", ReadIntentSummary},
		{"short version of full reply", "Give me the short version of the full reply", ReadIntentSummary},
		{"briefly what did they say", "Briefly, tell me what they said", ReadIntentSummary},
		{"tldr", "TL;DR what did they say", ReadIntentSummary},
		{"the gist", "Just give me the gist of what they said", ReadIntentSummary},

		// Fact-only / normal questions -> ReadIntentDefault.
		{"fact only color", "What color did they pick?", ReadIntentDefault},
		{"fact only how many votes exactly", "How many votes exactly?", ReadIntentDefault},
		{"fact only tell me how many votes exactly", "Tell me how many votes there were exactly", ReadIntentDefault},
		{"fact only did holly reply with exactly five votes", "Did Holly reply with exactly five votes?", ReadIntentDefault},
		{"fact only what exactly is the deadline in message", "What exactly is the deadline Holly gave in her message?", ReadIntentDefault},
		{"fact only eta", "When did the designer say it would be ready?", ReadIntentDefault},
		{"status check", "Is build-red running?", ReadIntentDefault},
		{"empty", "   ", ReadIntentDefault},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyReadIntent(tc.utterance); got != tc.want {
				t.Fatalf("ClassifyReadIntent(%q) = %q, want %q", tc.utterance, got, tc.want)
			}
		})
	}
}

func TestResolveTurnExact(t *testing.T) {
	exactReq := []FactRequest{{Kind: KindReplies, Exact: true}}
	normalReq := []FactRequest{{Kind: KindReplies, Exact: false}}

	// Explicit summary override overrides stray model exact=true.
	if exact, intent := ResolveTurnExact("tell me what they said in a nutshell", exactReq); exact || intent != ReadIntentSummary {
		t.Fatalf("summary override: got exact=%v intent=%q, want false/summary", exact, intent)
	}
	// Fact-only utterance overrides stray model exact=true.
	if exact, intent := ResolveTurnExact("what color did they pick?", exactReq); exact || intent != ReadIntentDefault {
		t.Fatalf("fact-only: got exact=%v intent=%q, want false/default", exact, intent)
	}
	// Explicit exact utterance selects exact even when model omitted exact=true.
	if exact, intent := ResolveTurnExact("what did they say exactly?", normalReq); !exact || intent != ReadIntentExact {
		t.Fatalf("explicit exact: got exact=%v intent=%q, want true/exact", exact, intent)
	}
	// Pure audio turn (empty utterance) honors per-turn model exact flag.
	if exact, intent := ResolveTurnExact("", exactReq); !exact || intent != ReadIntentExact {
		t.Fatalf("audio exact: got exact=%v intent=%q, want true/exact", exact, intent)
	}
	if exact, intent := ResolveTurnExact("", normalReq); exact || intent != ReadIntentDefault {
		t.Fatalf("audio default: got exact=%v intent=%q, want false/default", exact, intent)
	}
}

func TestParseArgsExact(t *testing.T) {
	args, err := ParseArgs(map[string]any{
		"facts": []any{
			map[string]any{"kind": "replies", "target_hint": "build-red", "exact": true},
		},
	})
	if err != nil {
		t.Fatalf("ParseArgs(exact=true): %v", err)
	}
	if len(args.Facts) != 1 || !args.Facts[0].Exact {
		t.Fatalf("got %+v, want Exact=true", args.Facts)
	}

	if _, err := ParseArgs(map[string]any{
		"facts": []any{
			map[string]any{"kind": "replies", "exact": "yes"},
		},
	}); err == nil {
		t.Fatal("non-boolean exact must be rejected")
	}
}

func TestValidateExactRead(t *testing.T) {
	const body = "First, I requested clarification on the release checklist. Second, I shared an earlier riddle about a clock. Third, I chose teal."
	base := Facts{
		Status: StatusOK,
		AsOf:   time.Now().UTC(),
		Facts: []Fact{{
			Ref:        "f1",
			Kind:       FactReply,
			Speaker:    "build-red",
			Project:    "red",
			QuotedText: body,
			Verified:   true,
			MessageID:  "msg-1",
			AgentID:    "agent-1",
		}},
		KnownNames: []string{"build-red", "red", "ops-admin"},
	}

	// Whole-quote verbatim passes.
	if vs := ValidateExactRead("The build-red agent said "+body, base, GroundingContext{}); len(vs) != 0 {
		t.Fatalf("verbatim exact read rejected: %v", vs)
	}
	// Paraphrase/summary must fail (never pass a summary as a quote).
	if vs := ValidateExactRead("The build-red agent asked for clarification, told a riddle, and picked teal.", base, GroundingContext{}); len(vs) == 0 {
		t.Fatal("paraphrase/summary must be rejected by ValidateExactRead")
	}
	// Missing parent (Verified=false) must fail.
	unverified := base
	unverified.Facts = []Fact{base.Facts[0]}
	unverified.Facts[0].Verified = false
	if vs := ValidateExactRead("The build-red agent said "+body, unverified, GroundingContext{}); len(vs) == 0 {
		t.Fatal("missing parent (Verified=false) must be rejected by ValidateExactRead")
	}
	// Truncated original must fail.
	truncated := base
	truncated.Facts = []Fact{base.Facts[0]}
	truncated.Facts[0].Truncated = true
	if vs := ValidateExactRead("The build-red agent said "+body, truncated, GroundingContext{}); len(vs) == 0 {
		t.Fatal("truncated original must be rejected by ValidateExactRead")
	}
	// Non-OK status must fail.
	empty := base
	empty.Status = StatusEmpty
	empty.Facts = nil
	if vs := ValidateExactRead("The build-red agent said "+body, empty, GroundingContext{}); len(vs) == 0 {
		t.Fatal("non-OK facts must be rejected by ValidateExactRead")
	}
}

func TestExactQuoteExceedsSpeechLimit(t *testing.T) {
	shortFacts := Facts{
		Status: StatusOK,
		Facts:  []Fact{{Kind: FactReply, Speaker: "build-red", QuotedText: "Short reply.", Verified: true}},
	}
	if ExactQuoteExceedsSpeechLimit(shortFacts) {
		t.Fatal("short reply must not exceed speech limit")
	}
	longBody := make([]byte, 520)
	for i := range longBody {
		longBody[i] = 'a'
	}
	longFacts := Facts{
		Status: StatusOK,
		Facts:  []Fact{{Kind: FactReply, Speaker: "build-red", QuotedText: string(longBody), Verified: true}},
	}
	if !ExactQuoteExceedsSpeechLimit(longFacts) {
		t.Fatal("520-char reply must report ExactQuoteExceedsSpeechLimit=true")
	}
}

func TestExtractTopicTermsAndMatch(t *testing.T) {
	terms := ExtractTopicTerms("What exactly did Holly say on the poll?", "holly", "")
	if len(terms) != 1 || terms[0] != "poll" {
		t.Fatalf("ExtractTopicTerms = %v, want [poll]", terms)
	}
	if none := ExtractTopicTerms("What did build-red say exactly?", "build-red", ""); len(none) != 0 {
		t.Fatalf("ExtractTopicTerms without topic = %v, want empty", none)
	}
	pollFact := Fact{Kind: FactReply, Speaker: "holly", Project: "alpha", QuotedText: "I voted for Tuesday on the poll."}
	cssFact := Fact{Kind: FactReply, Speaker: "holly", Project: "alpha", QuotedText: "Finished updating the CSS layout."}
	if !FactMatchesTopic(pollFact, terms) {
		t.Fatal("pollFact must match [poll]")
	}
	if FactMatchesTopic(cssFact, terms) {
		t.Fatal("cssFact must not match [poll]")
	}
}
