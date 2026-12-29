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

package catalog

import (
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

func TestResolve_MinimalFreshSessionNeverPromisesUnavailableTasks(t *testing.T) {
	snap := Resolve(SessionFacts{
		Revision: 1,
		Provider: "gemini",
	})
	if len(snap.AllowedReadKinds()) != 0 {
		t.Fatalf("expected 0 allowed read kinds, got %v", snap.AllowedReadKinds())
	}
	if snap.SendMode != SendModeUnavailable {
		t.Fatalf("SendMode = %q, want unavailable", snap.SendMode)
	}
	if snap.AllowsTask(TaskPreviousAnswer) {
		t.Fatalf("fresh session must not allow TaskPreviousAnswer")
	}
	if snap.AllowsTask(TaskGeneralReasoning) {
		t.Fatalf("fresh session must not allow TaskGeneralReasoning")
	}
	if len(snap.WebHelpItems()) != 0 {
		t.Fatalf("expected 0 web help items, got %v", snap.WebHelpItems())
	}
	if snap.WebHelpStatus() != "limited" {
		t.Fatalf("WebHelpStatus = %q, want limited", snap.WebHelpStatus())
	}
	help := RenderSpokenHelp(snap, false)
	if strings.Contains(strings.ToLower(help), "repeat") || strings.Contains(strings.ToLower(help), "quick") {
		t.Fatalf("minimal fresh help must not promise unbacked tasks: %q", help)
	}
	if !strings.Contains(help, "No Voice tasks are available") {
		t.Fatalf("unexpected minimal help: %q", help)
	}
}

func TestResolve_ConstantDraftWireCapVariedSendPolicy(t *testing.T) {
	cases := []struct {
		name           string
		facts          SessionFacts
		wantMode       SendMode
		wantSubstr     string
		forbidSubstrs  []string
		wantInWebItems bool
	}{
		{
			name: "immediate_send_never_promises_draft_review",
			facts: SessionFacts{
				AuthorizedAgentCount: 2,
				EnforcePreSendGround: false,
				ClientSupportsDraft:  true,
			},
			wantMode:       SendModeImmediate,
			wantSubstr:     "send a message to an agent",
			forbidSubstrs:  []string{"draft", "review", "blank message"},
			wantInWebItems: true,
		},
		{
			name: "draft_confirm_verified_speech",
			facts: SessionFacts{
				AuthorizedAgentCount:           2,
				EnforcePreSendGround:           true,
				ProviderHasVerifiedSpeechInput: true,
				ClientSupportsDraft:            true,
			},
			wantMode:       SendModeDraftConfirm,
			wantSubstr:     DraftConfirmSpokenPhrase,
			forbidSubstrs:  []string{"blank message"},
			wantInWebItems: true,
		},
		{
			name: "blank_composer_verbatim_copy",
			facts: SessionFacts{
				AuthorizedAgentCount:           2,
				EnforcePreSendGround:           true,
				ProviderHasVerifiedSpeechInput: false,
				ClientSupportsDraft:            true,
			},
			wantMode:       SendModeBlankComposer,
			wantSubstr:     BlankComposerSpokenPhrase,
			forbidSubstrs:  []string{"prepare a draft"},
			wantInWebItems: true,
		},
		{
			name: "blank_composer_omitted_when_client_lacks_draft",
			facts: SessionFacts{
				AuthorizedAgentCount:           2,
				EnforcePreSendGround:           true,
				ProviderHasVerifiedSpeechInput: false,
				ClientSupportsDraft:            false,
			},
			wantMode:       SendModeUnavailable,
			forbidSubstrs:  []string{"send a message", "prepare a draft", "blank message"},
			wantInWebItems: false,
		},
		{
			name: "zero_authorized_agents_omits_send",
			facts: SessionFacts{
				AuthorizedAgentCount: 0,
				EnforcePreSendGround: false,
				ClientSupportsDraft:  true,
			},
			wantMode:       SendModeUnavailable,
			forbidSubstrs:  []string{"send a message", "prepare a draft", "blank message"},
			wantInWebItems: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap := Resolve(tc.facts)
			if snap.SendMode != tc.wantMode {
				t.Fatalf("SendMode = %q, want %q", snap.SendMode, tc.wantMode)
			}
			help := RenderSpokenHelp(snap, false)
			if tc.wantSubstr != "" && !strings.Contains(help, tc.wantSubstr) {
				t.Fatalf("spoken help %q missing %q", help, tc.wantSubstr)
			}
			for _, forbid := range tc.forbidSubstrs {
				if strings.Contains(strings.ToLower(help), strings.ToLower(forbid)) {
					t.Fatalf("spoken help %q must not contain %q", help, forbid)
				}
			}
			hasWebContact := false
			for _, it := range snap.WebHelpItems() {
				if it.TaskID == string(TaskContactAgent) {
					hasWebContact = true
				}
			}
			if hasWebContact != tc.wantInWebItems {
				t.Fatalf("web items has contact_agent=%v, want %v", hasWebContact, tc.wantInWebItems)
			}
		})
	}
}

func TestResolve_MemorySplitIndependentDerivation(t *testing.T) {
	// Missing propose_memory while existing memory context + list_memory work.
	snap := Resolve(SessionFacts{
		MemoryEnabled:                 true,
		MemorySnapshotLoaded:          true,
		ProviderSupportsMemoryContext: true,
		ProviderSupportsListMemory:    true,
		ProviderSupportsProposeMemory: false,
		ClientSupportsMemory:          true,
	})
	if !snap.AllowsMemoryUse() {
		t.Fatal("expected TaskMemoryUse available")
	}
	if !snap.AllowsMemoryList() {
		t.Fatal("expected TaskMemoryList available")
	}
	if snap.AllowsMemoryPropose() {
		t.Fatal("expected TaskMemoryPropose unavailable when provider lacks propose_memory")
	}
	for _, it := range snap.WebHelpItems() {
		if it.TaskID == string(TaskMemoryPropose) {
			t.Fatal("web items must omit memory_propose when unavailable")
		}
	}
}

func TestResolve_InboxGatedIndependentlyOfRecall(t *testing.T) {
	snap := Resolve(SessionFacts{
		RecallEnabled:          false,
		InboxReadAvailable:     true,
		ProviderSupportsRecall: true,
		ClientSupportsRecall:   true,
	})
	if !slices.Equal(snap.AllowedReadKinds(), []recall.Kind{recall.KindInbox}) {
		t.Fatalf("AllowedReadKinds = %v, want [inbox]", snap.AllowedReadKinds())
	}
	if !snap.InboxReadAvailable() {
		t.Fatal("expected InboxReadAvailable true")
	}
}

func TestResolve_InboxModeAdaptsToVerifiedSpeechInput(t *testing.T) {
	base := SessionFacts{
		Revision:               1,
		RecallEnabled:          true,
		InboxReadAvailable:     true,
		AuthorizedAgentCount:   1,
		EnforcePreSendGround:   true,
		ProviderSupportsRecall: true,
		ClientSupportsDraft:    true,
		ClientSupportsRecall:   true,
	}

	t.Run("verified_speech_keeps_spoken_inbox_help", func(t *testing.T) {
		facts := base
		facts.Provider = "openai"
		facts.CallerCanOpenInbox = true
		facts.ProviderHasVerifiedSpeechInput = true

		snap := Resolve(facts)
		if snap.InboxMode != InboxModeSpoken {
			t.Fatalf("InboxMode = %q, want %q", snap.InboxMode, InboxModeSpoken)
		}
		if !snap.AllowsReadKind(recall.KindInbox) {
			t.Fatal("expected KindInbox allowed")
		}
		pos := RenderSpokenHelp(snap, false)
		if !strings.Contains(pos, "check your Scion Inbox") {
			t.Fatalf("positive help %q missing spoken Inbox clause", pos)
		}
		if !strings.Contains(pos, "Try asking: What needs my attention?") {
			t.Fatalf("positive help %q missing spoken Inbox example", pos)
		}
		neg := RenderSpokenHelp(snap, true)
		if !strings.Contains(neg, "I can tell you what’s waiting in your Inbox.") {
			t.Fatalf("negative help %q missing spoken Inbox line", neg)
		}
		var inboxItem *WebHelpItem
		for _, it := range snap.WebHelpItems() {
			if it.TaskID == string(TaskInboxSummary) {
				cp := it
				inboxItem = &cp
				break
			}
		}
		if inboxItem == nil || inboxItem.Label != "Check your Scion Inbox" || inboxItem.ExampleAsk != "What needs my attention?" {
			t.Fatalf("web inbox item = %+v", inboxItem)
		}
	})

	t.Run("unverified_speech_with_open_inbox_uses_limitation_and_open_route", func(t *testing.T) {
		facts := base
		facts.Provider = "gemini"
		facts.CallerCanOpenInbox = true
		facts.ProviderHasVerifiedSpeechInput = false

		snap := Resolve(facts)
		if snap.InboxMode != InboxModeUnverifiedVoice {
			t.Fatalf("InboxMode = %q, want %q", snap.InboxMode, InboxModeUnverifiedVoice)
		}
		// Trusted-input Inbox reads must remain allowed internally in AllowedReadKinds.
		if !snap.AllowsReadKind(recall.KindInbox) {
			t.Fatal("expected KindInbox to remain allowed for trusted-input requests")
		}
		pos := RenderSpokenHelp(snap, false)
		if !strings.Contains(pos, UnverifiedVoiceInboxOpenPhrase) {
			t.Fatalf("positive help %q missing %q", pos, UnverifiedVoiceInboxOpenPhrase)
		}
		if strings.Count(pos, UnverifiedVoiceInboxLimitationPhrase) != 1 {
			t.Fatalf("positive help %q duplicated Inbox limitation", pos)
		}
		if strings.Count(pos, "I can’t approve a decision for you.") != 1 {
			t.Fatalf("positive help %q must include approval boundary once", pos)
		}
		if strings.Contains(pos, "Try asking: What needs my attention?") {
			t.Fatalf("positive help %q must not steer voice users into unverified Inbox ask", pos)
		}
		if strings.Contains(pos, "I can check your Scion Inbox") {
			t.Fatalf("positive help %q must not claim unconditional voice Inbox check", pos)
		}
		if !strings.Contains(pos, "Try asking: What did the designer say?") {
			t.Fatalf("positive help %q should offer a voice-workable example ask", pos)
		}
		neg := RenderSpokenHelp(snap, true)
		wantNeg := UnverifiedVoiceInboxOpenPhrase + " I can’t approve a decision for you."
		if neg != wantNeg {
			t.Fatalf("negative help = %q, want %q", neg, wantNeg)
		}
		for _, it := range snap.WebHelpItems() {
			if it.TaskID == string(TaskInboxSummary) {
				t.Fatalf("web help items must omit inbox_summary when voice cannot verify Inbox: %+v", it)
			}
		}
		wantBoundary := UnverifiedVoiceInboxOpenPhrase + " I can’t approve a decision for you."
		if snap.WebHelpBoundary() != wantBoundary {
			t.Fatalf("WebHelpBoundary = %q, want %q", snap.WebHelpBoundary(), wantBoundary)
		}
		inst := ProviderInstruction(snap)
		if !strings.Contains(inst, "cannot be checked by voice") || !strings.Contains(inst, "open Scion Inbox to review it") {
			t.Fatalf("ProviderInstruction = %q, want voice limitation and open route", inst)
		}
		for name, text := range map[string]string{
			"positive_help": pos,
			"negative_help": neg,
			"web_boundary":  snap.WebHelpBoundary(),
			"instruction":   inst,
		} {
			if strings.Contains(strings.ToLower(text), "type") || strings.Contains(strings.ToLower(text), "typing") {
				t.Fatalf("%s must not suggest typing: %q", name, text)
			}
		}
	})

	t.Run("unverified_speech_without_open_inbox_uses_limitation_only", func(t *testing.T) {
		facts := base
		facts.Provider = "gemini"
		facts.CallerCanOpenInbox = false
		facts.ProviderHasVerifiedSpeechInput = false

		snap := Resolve(facts)
		if snap.InboxMode != InboxModeUnverifiedVoice {
			t.Fatalf("InboxMode = %q, want %q", snap.InboxMode, InboxModeUnverifiedVoice)
		}
		pos := RenderSpokenHelp(snap, false)
		if !strings.Contains(pos, UnverifiedVoiceInboxLimitationPhrase) {
			t.Fatalf("positive help %q missing %q", pos, UnverifiedVoiceInboxLimitationPhrase)
		}
		if strings.Count(pos, UnverifiedVoiceInboxLimitationPhrase) != 1 {
			t.Fatalf("positive help %q duplicated Inbox limitation", pos)
		}
		if strings.Count(pos, "I can’t approve a decision for you.") != 1 {
			t.Fatalf("positive help %q must include approval boundary once", pos)
		}
		if strings.Contains(strings.ToLower(pos), "open scion inbox") {
			t.Fatalf("positive help %q must omit Open Scion Inbox route when CallerCanOpenInbox is false", pos)
		}
		neg := RenderSpokenHelp(snap, true)
		wantNeg := UnverifiedVoiceInboxLimitationPhrase + " I can’t approve a decision for you."
		if neg != wantNeg {
			t.Fatalf("negative help = %q, want %q", neg, wantNeg)
		}
		for _, it := range snap.WebHelpItems() {
			if it.TaskID == string(TaskInboxSummary) {
				t.Fatalf("web help items must omit inbox_summary when voice cannot verify Inbox: %+v", it)
			}
		}
		wantBoundary := UnverifiedVoiceInboxLimitationPhrase + " I can’t approve a decision for you."
		if snap.WebHelpBoundary() != wantBoundary {
			t.Fatalf("WebHelpBoundary = %q, want %q", snap.WebHelpBoundary(), wantBoundary)
		}
		inst := ProviderInstruction(snap)
		if !strings.Contains(inst, "cannot be checked by voice") || strings.Contains(strings.ToLower(inst), "open scion inbox") {
			t.Fatalf("ProviderInstruction = %q, want limitation without open route", inst)
		}
		for name, text := range map[string]string{
			"positive_help": pos,
			"negative_help": neg,
			"web_boundary":  snap.WebHelpBoundary(),
			"instruction":   inst,
		} {
			if strings.Contains(strings.ToLower(text), "type") || strings.Contains(strings.ToLower(text), "typing") {
				t.Fatalf("%s must not suggest typing: %q", name, text)
			}
		}
	})

	t.Run("inbox_unavailable_omits_inbox_task", func(t *testing.T) {
		facts := base
		facts.Provider = "gemini"
		facts.InboxReadAvailable = false
		facts.CallerCanOpenInbox = false
		facts.ProviderHasVerifiedSpeechInput = false

		snap := Resolve(facts)
		if snap.InboxMode != InboxModeUnavailable {
			t.Fatalf("InboxMode = %q, want %q", snap.InboxMode, InboxModeUnavailable)
		}
		if snap.AllowsReadKind(recall.KindInbox) {
			t.Fatal("expected KindInbox disallowed")
		}
		if strings.Contains(RenderSpokenHelp(snap, false), "Inbox") {
			t.Fatalf("positive help must not mention unavailable Inbox: %q", RenderSpokenHelp(snap, false))
		}
		if !strings.Contains(RenderSpokenHelp(snap, true), "I can’t access your Scion Inbox here.") {
			t.Fatalf("negative help = %q", RenderSpokenHelp(snap, true))
		}
	})
}

func TestMatchHelpIntent_PositiveNegativeAndQuotedGuard(t *testing.T) {
	if ok, neg := MatchHelpIntent("What can you help me with?"); !ok || neg {
		t.Fatalf("expected positive help, got ok=%v neg=%v", ok, neg)
	}
	if ok, neg := MatchHelpIntent("What can't you do?"); !ok || !neg {
		t.Fatalf("expected negative help, got ok=%v neg=%v", ok, neg)
	}
	if ok, neg := MatchHelpIntent(`Holly said "what can you do?" earlier`); ok {
		t.Fatalf("quoted help phrase must not trigger help (ok=%v neg=%v)", ok, neg)
	}
}

func TestClassifySourceMismatch(t *testing.T) {
	bothSnap := Resolve(SessionFacts{
		RecallEnabled:           true,
		InboxReadAvailable:      true,
		VoiceQueueReadAvailable: true,
		ProviderSupportsRecall:  true,
		ClientSupportsRecall:    true,
	})
	noInboxSnap := Resolve(SessionFacts{
		RecallEnabled:          true,
		InboxReadAvailable:     false,
		ProviderSupportsRecall: true,
		ClientSupportsRecall:   true,
	})

	repliesReq := []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "holly"}}
	inboxReq := []recall.FactRequest{{Kind: recall.KindInbox}}

	// Forward: unambiguous Inbox ask + stray replies call (hint not in transcript) -> rewrite when Inbox available.
	if act, _ := ClassifySourceMismatch("What needs my attention?", repliesReq, bothSnap); act != SourceMismatchRewriteInbox {
		t.Fatalf("got %q, want rewrite_inbox", act)
	}
	if act, _ := ClassifySourceMismatch("What's in my inbox?", repliesReq, bothSnap); act != SourceMismatchRewriteInbox {
		t.Fatalf("bare inbox ask with stray target_hint got %q, want rewrite_inbox", act)
	}
	// Forward: unambiguous Inbox ask + replies call -> unavailable_here when Inbox off.
	if act, text := ClassifySourceMismatch("What's in my inbox?", repliesReq, noInboxSnap); act != SourceMismatchInboxUnavailable || text != CanonicalInboxUnavailableText {
		t.Fatalf("got (%q, %q), want (%q, %q)", act, text, SourceMismatchInboxUnavailable, CanonicalInboxUnavailableText)
	}
	// Negative controls: named-agent replies queries mentioning "inbox" as a topic must NOT rewrite to inbox.
	topicCases := []struct {
		utterance string
		reqs      []recall.FactRequest
	}{
		{
			utterance: "Catch me up on Holly's last three messages about the inbox redesign",
			reqs:      []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "holly", Limit: 3}},
		},
		{
			utterance: "Did Holly reply about the scion inbox bug?",
			reqs:      []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "holly"}},
		},
		{
			utterance: "Tell me what the reporter said about my inbox",
			reqs:      []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "reporter"}},
		},
	}
	for _, tc := range topicCases {
		if act, _ := ClassifySourceMismatch(tc.utterance, tc.reqs, bothSnap); act != SourceMismatchNone {
			t.Fatalf("topic-mention utterance %q must not rewrite to inbox, got %q", tc.utterance, act)
		}
	}
	// Reverse: model proposes inbox while trusted transcript names unplayed Voice replies.
	if act, _ := ClassifySourceMismatch("Which voice replies haven't played?", inboxReq, bothSnap); act != SourceMismatchRejectInboxForReplies {
		t.Fatalf("got %q, want reject_inbox_for_replies", act)
	}
	// Ambiguous: "What's waiting for me?" with both sources available -> clarify before reading either.
	if act, text := ClassifySourceMismatch("What's waiting for me?", repliesReq, bothSnap); act != SourceMismatchClarifyAmbiguous || text != CanonicalInboxAmbiguousText {
		t.Fatalf("got (%q, %q), want clarify_ambiguous", act, text)
	}
	// Quoted phrase guard: never route from a quoted phrase alone.
	if act, _ := ClassifySourceMismatch(`Holly said "check my inbox"`, repliesReq, bothSnap); act != SourceMismatchNone {
		t.Fatalf("quoted phrase must not trigger mismatch, got %q", act)
	}
	// Audio-only (empty transcript): no mismatch classification.
	if act, _ := ClassifySourceMismatch("", repliesReq, bothSnap); act != SourceMismatchNone {
		t.Fatalf("empty transcript must return none, got %q", act)
	}
}

func TestClassifySourceMismatchWithPending(t *testing.T) {
	snap := Resolve(SessionFacts{
		RecallEnabled: true, InboxReadAvailable: true, VoiceQueueReadAvailable: true,
		ProviderSupportsRecall: true, ClientSupportsRecall: true,
	})
	inboxReq := []recall.FactRequest{{Kind: recall.KindInbox}}
	for _, u := range []string{
		"Catch me up", "catch me up.", "Please catch me up", "Catch me up on my pending messages",
	} {
		if act, _ := ClassifySourceMismatchWithPending(u, inboxReq, snap, 3); act != SourceMismatchRoutePendingReplies {
			t.Errorf("%q with pending replies: got %q, want route_pending_replies", u, act)
		}
		if act, _ := ClassifySourceMismatchWithPending(u, inboxReq, snap, 0); act != SourceMismatchNone {
			t.Errorf("%q with nothing pending: got %q, want none", u, act)
		}
	}
	for _, u := range []string{
		"Check my Scion inbox", "Summarize my inbox", "What needs my attention?",
		`Holly said "catch me up"`, "Catch me up on Holly's last three messages",
	} {
		if act, _ := ClassifySourceMismatchWithPending(u, inboxReq, snap, 3); act != SourceMismatchNone {
			t.Errorf("%q must keep the Inbox read, got %q", u, act)
		}
	}
	// A replies proposal is never re-routed by the pending check.
	if act, _ := ClassifySourceMismatchWithPending("catch me up", []recall.FactRequest{{Kind: recall.KindReplies}}, snap, 3); act != SourceMismatchNone {
		t.Errorf("replies proposal got %q", act)
	}
	// Ambiguous asks clarify aloud instead of guessing, even without a catalog.
	act, text := ClassifySourceMismatchWithPending("What's waiting for me?", inboxReq, Snapshot{}, 3)
	if act != SourceMismatchClarifyAmbiguous || text != CanonicalInboxAmbiguousText {
		t.Errorf("ambiguous: got (%q, %q)", act, text)
	}
	// Missing transcript: nothing to route from.
	if act, _ := ClassifySourceMismatchWithPending("", inboxReq, snap, 3); act != SourceMismatchNone {
		t.Errorf("empty transcript got %q", act)
	}
}

func TestClassifySourceMismatch_SendShapedInbox(t *testing.T) {
	snap := Resolve(SessionFacts{
		RecallEnabled:           true,
		InboxReadAvailable:      true,
		VoiceQueueReadAvailable: true,
		ProviderSupportsRecall:  true,
		ClientSupportsRecall:    true,
	})
	inboxReq := []recall.FactRequest{{Kind: recall.KindInbox}}

	for _, q := range []string{
		"Send agent Build a message",
		"Ask Build to tell me a color",
		"Please tell Deploy to start",
		"Let Build know the tests pass",
	} {
		act, text := ClassifySourceMismatchWithPending(q, inboxReq, snap, 0)
		if act != SourceMismatchRejectInboxForSend || text != CanonicalInboxSendShapedText {
			t.Errorf("%q: got (%q, %q), want send-shaped rejection", q, act, text)
		}
	}

	// Legitimate Inbox reads, addressing the assistant, and absent input are untouched.
	for _, q := range []string{
		"What's in my inbox?",
		"Tell me what needs my attention",
		"Send me my inbox summary",
		"Ask me what's in my inbox",
		"Tell us what needs attention",
		"Send us the summary",
		"Check my inbox",
		"",
	} {
		if act, _ := ClassifySourceMismatchWithPending(q, inboxReq, snap, 0); act != SourceMismatchNone {
			t.Errorf("%q: got %q, want none", q, act)
		}
	}

	// A quoted send phrase is data, not a send request.
	if act, _ := ClassifySourceMismatchWithPending(`Read my inbox "send Build a message"`, inboxReq, snap, 0); act == SourceMismatchRejectInboxForSend {
		t.Errorf("quoted send phrase must not trigger send rejection")
	}

	// Only Inbox proposals are intercepted.
	repliesReq := []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "build"}}
	if act, _ := ClassifySourceMismatchWithPending("Ask Build to tell me a color", repliesReq, snap, 0); act != SourceMismatchNone {
		t.Errorf("replies proposal: got %q, want none", act)
	}
}

func TestResolve_VoicePendingUnverifiedHelpSaysTapPlay(t *testing.T) {
	unverified := Resolve(SessionFacts{
		Revision:                       1,
		Provider:                       "gemini",
		VoiceQueueReadAvailable:        true,
		ProviderHasVerifiedSpeechInput: false,
	})
	pos := RenderSpokenHelp(unverified, false)
	if !strings.Contains(pos, UnverifiedVoicePlayHint) {
		t.Fatalf("unverified positive help missing %q: %q", UnverifiedVoicePlayHint, pos)
	}
	neg := RenderSpokenHelp(unverified, true)
	if !strings.Contains(neg, UnverifiedVoicePlayHint) {
		t.Fatalf("unverified negative help missing %q: %q", UnverifiedVoicePlayHint, neg)
	}
	inst := ProviderInstruction(unverified)
	if !strings.Contains(inst, UnverifiedVoicePlayHint) {
		t.Fatalf("unverified provider instruction missing %q: %q", UnverifiedVoicePlayHint, inst)
	}
	var foundPending bool
	for _, rt := range unverified.Tasks {
		if rt.Def.ID == TaskVoicePending {
			foundPending = true
			if rt.Def.BoundaryPhrase != UnverifiedVoicePlayHint {
				t.Fatalf("TaskVoicePending BoundaryPhrase = %q, want %q", rt.Def.BoundaryPhrase, UnverifiedVoicePlayHint)
			}
		}
	}
	if !foundPending {
		t.Fatal("TaskVoicePending not found in snapshot")
	}

	verified := Resolve(SessionFacts{
		Revision:                       1,
		Provider:                       "openai",
		VoiceQueueReadAvailable:        true,
		ProviderHasVerifiedSpeechInput: true,
	})
	if strings.Contains(ProviderInstruction(verified), "cannot be played by voice") {
		t.Fatalf("verified provider instruction must not forbid voice playback: %q", ProviderInstruction(verified))
	}
}
