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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/ground"
)

var noSilentDir = []DirectoryAgent{
	{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
	{AgentID: "canary-zebra", Project: "atlas", DisplayName: "Canary Zebra", Role: "canary", Allowed: true},
}

type noSilentRun struct {
	sess  *Session
	disp  *SimDispatcher
	epoch uint64
}

// runNoSilentEvidenceTurn runs one enforced-grounding turn where the provider
// proposes a send to build/atlas and the sealed evidence is ev.
func runNoSilentEvidenceTurn(t *testing.T, ev *InputEvidence, setup func(*Session)) noSilentRun {
	t.Helper()
	return runNoSilentEvidenceTurnCall(t, ProviderToolCall{TargetHint: "build", ProjectHint: "atlas", Body: "the test passed"}, ev, setup)
}

func runNoSilentEvidenceTurnCall(t *testing.T, call ProviderToolCall, ev *InputEvidence, setup func(*Session)) noSilentRun {
	t.Helper()
	prov := NewSimProvider()
	prov.RegisterUtteranceRouteWithEvidence("route_ns", call, ev)
	disp := NewSimDispatcher(noSilentDir)
	sess := NewSession(prov, disp, SessionConfig{
		SessionID:            "vs_no_silent",
		Clock:                func() time.Time { return time.Date(2026, 12, 22, 17, 0, 0, 0, time.UTC) },
		EnforcePreSendGround: true,
		DraftSink:            &memDraftSink{},
		Directory:            noSilentDir,
	})
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "u_ns", StreamID: 1, Trigger: TriggerToggle, Audio: DefaultAudioFormat(),
	}, "req_ns", "route_ns"); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}
	if _, err := sess.AdmitCommit(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: "u_ns", StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndEOF,
	}); err != nil {
		t.Fatalf("AdmitCommit: %v", err)
	}
	if setup != nil {
		setup(sess) // after admission, before the turn runs
	}
	sess.RunQueuedTurns(context.Background(), nil, nil)
	return noSilentRun{sess: sess, disp: disp, epoch: ready.Epoch}
}

// outcome summarizes what the client observed for the turn.
type noSilentOutcome struct {
	captions []CaptionUpdateMessage
	starts   []PlaybackStartMessage
	frames   int
}

func (r noSilentRun) observe() noSilentOutcome {
	var o noSilentOutcome
	msgs, frames := r.sess.DrainOutbound()
	for _, m := range msgs {
		switch v := m.(type) {
		case CaptionUpdateMessage:
			if v.Speaker == CaptionSpeakerAssistant {
				o.captions = append(o.captions, v)
			}
		case PlaybackStartMessage:
			o.starts = append(o.starts, v)
		}
	}
	o.frames = len(frames)
	return o
}

func noSilentTimelineCategory(sess *Session, want NoDispatchCategory) bool {
	for _, ev := range sess.Timeline() {
		if ev.Kind == TimelineNoDispatch && ev.Detail == "u_ns category="+string(want) {
			return true
		}
	}
	return false
}

func TestNoSilentTurn_QuietVerdictCategoriesSpeakOnceWithZeroSends(t *testing.T) {
	cases := []struct {
		name string
		ev   *InputEvidence
		want NoDispatchCategory
		text string
	}{
		{"unclear_intent", &InputEvidence{Text: "what a nice day", Final: true, Source: "sim"}, NoDispatchUnclearIntent, NoDispatchUnclearIntentText},
		{"recipient_verification", &InputEvidence{Text: "Tell Build in Atlas", Final: false, Source: "sim"}, NoDispatchRecipientVerification, NoDispatchRecipientVerificationText},
		{"temporary_failure", &InputEvidence{Text: "Tell Build in Atlas the test passed", Final: true, Unavailable: true, Source: "sim"}, NoDispatchTemporaryFailure, NoDispatchTemporaryFailureText},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := runNoSilentEvidenceTurn(t, tc.ev, nil)
			if n := len(r.disp.SentDMs()); n != 0 {
				t.Fatalf("sent %d DMs, want 0", n)
			}
			o := r.observe()
			if len(o.captions) != 1 || o.captions[0].Text != tc.text {
				t.Fatalf("captions = %+v, want exactly one %q", o.captions, tc.text)
			}
			if len(o.starts) != 1 || o.frames == 0 {
				t.Fatalf("playbacks=%d frames=%d, want one audible playback", len(o.starts), o.frames)
			}
			if o.captions[0].PlaybackID != o.starts[0].PlaybackID {
				t.Fatalf("caption not bound to the audible playback: %+v vs %+v", o.captions[0], o.starts[0])
			}
			if !noSilentTimelineCategory(r.sess, tc.want) {
				t.Fatalf("timeline lacks category %q: %+v", tc.want, r.sess.Timeline())
			}
		})
	}
}

func TestClassifyQuietVerdict(t *testing.T) {
	cases := map[ground.Reason]NoDispatchCategory{
		ground.ReasonRecipientNotGrounded: NoDispatchRecipientVerification,
		ground.ReasonRecipientInQuote:     NoDispatchRecipientVerification,
		ground.ReasonRecipientMismatch:    NoDispatchRecipientVerification,
		ground.ReasonRecipientDenied:      NoDispatchRecipientVerification,
		ground.ReasonMissingEvidence:      NoDispatchTemporaryFailure,
		ground.ReasonCanceledEvidence:     NoDispatchTemporaryFailure,
		ground.ReasonNoIntent:             NoDispatchUnclearIntent,
		ground.ReasonQuotedOrExample:      NoDispatchUnclearIntent,
	}
	for reason, want := range cases {
		got, ok := classifyQuietVerdict(reason)
		if !ok || got != want {
			t.Errorf("classifyQuietVerdict(%q) = %q,%v want %q", reason, got, ok, want)
		}
	}
	// Intentional silence stays silent.
	if _, ok := classifyQuietVerdict(ground.ReasonWithdrawn); ok {
		t.Error("withdrawn must stay silent")
	}
}

func TestNoDispatchLines_HaveMatchingBundledAudio(t *testing.T) {
	texts := []string{
		NoDispatchUnclearIntentText, NoDispatchTemporaryFailureText, NoDispatchRecipientVerificationText,
		NoDispatchUnsupportedText, ProjectCountUnavailableText, NoPriorAnswerText,
		NoDispatchRetryText, NoDispatchBodyPromptText, NoDispatchOfferAskText, NoDispatchOfferDeclinedText,
	}
	seen := map[string]bool{}
	for _, text := range texts {
		if seen[text] {
			t.Errorf("duplicate text %q: categories must be distinguishable", text)
		}
		seen[text] = true
		local := noDispatchLocalSpeech(text)
		if local == nil || local.Text != text {
			t.Fatalf("no bundled speech for %q", text)
		}
		if frames := local.Frames(DefaultAudioFormat()); len(frames) < 20 {
			t.Errorf("bundled speech for %q has %d frames", text, len(frames))
		}
	}
}

func TestNoSilentTurn_AwayStaysCaptionOnly(t *testing.T) {
	r := runNoSilentEvidenceTurn(t, &InputEvidence{Text: "what a nice day", Final: true, Source: "sim"}, func(sess *Session) {
		ep := sess.epoch
		if err := sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ep, Presence: PresenceAway,
		}); err != nil {
			t.Fatalf("away: %v", err)
		}
	})
	if n := len(r.disp.SentDMs()); n != 0 {
		t.Fatalf("sent %d DMs, want 0", n)
	}
	o := r.observe()
	if len(o.captions) != 1 || o.captions[0].Text != NoDispatchUnclearIntentText {
		t.Fatalf("captions = %+v, want one caption-only line", o.captions)
	}
	if len(o.starts) != 0 || o.frames != 0 || o.captions[0].PlaybackID != "" {
		t.Fatalf("away must stay silent: starts=%d frames=%d caption=%+v", len(o.starts), o.frames, o.captions[0])
	}
}

func TestNoSilentTurn_InterruptionStopsOnceAndNeverRepeats(t *testing.T) {
	r := runNoSilentEvidenceTurn(t, &InputEvidence{Text: "what a nice day", Final: true, Source: "sim"}, nil)
	msgs, _ := r.sess.DrainOutbound()
	var start PlaybackStartMessage
	for _, m := range msgs {
		if v, ok := m.(PlaybackStartMessage); ok {
			start = v
		}
	}
	if start.PlaybackID == "" {
		t.Fatal("expected audible playback before interruption")
	}
	if err := r.sess.HandleSessionCancel(SessionCancelMessage{
		V: ProtocolVersion, Type: TypeSessionCancel, Epoch: r.epoch,
		PlaybackID: start.PlaybackID, Generation: start.Generation, Reason: "user_barge_in",
	}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	r.sess.RunQueuedTurns(context.Background(), nil, nil)
	after := r.observe()
	if len(after.starts) != 0 {
		t.Fatalf("interrupted fallback restarted: %+v", after.starts)
	}
	for _, c := range after.captions {
		if c.Text == NoDispatchUnclearIntentText && c.PlaybackID == "" {
			t.Fatalf("interruption re-narrated the line as a second caption: %+v", c)
		}
	}
	if n := len(r.disp.SentDMs()); n != 0 {
		t.Fatalf("sent %d DMs, want 0", n)
	}
}

func TestNoSilentTurn_BodyClarificationKeepsSpecificPromptAudibly(t *testing.T) {
	// A known recipient with no wording: the specific body prompt is spoken
	// with a matching caption (not the generic unclear-intent line).
	r := runNoSilentEvidenceTurnCall(t,
		ProviderToolCall{TargetHint: "build", ProjectHint: "atlas", Body: ""},
		&InputEvidence{Text: "Tell Build in Atlas", Final: true, Source: "sim"}, nil)
	if n := len(r.disp.SentDMs()); n != 0 {
		t.Fatalf("sent %d DMs, want 0", n)
	}
	o := r.observe()
	if len(o.captions) != 1 || o.captions[0].Text != NoDispatchBodyPromptText {
		t.Fatalf("captions = %+v, want exactly one %q", o.captions, NoDispatchBodyPromptText)
	}
	if len(o.starts) != 1 || o.frames == 0 || o.captions[0].PlaybackID != o.starts[0].PlaybackID {
		t.Fatalf("body prompt not audible with its caption: starts=%d frames=%d", len(o.starts), o.frames)
	}
	if !noSilentTimelineCategory(r.sess, NoDispatchUnclearIntent) {
		t.Fatalf("timeline lacks unclear_intent category: %+v", r.sess.Timeline())
	}
}

func TestClassifySendOutcome_BodyClarificationKeepsBodyPrompt(t *testing.T) {
	cat, text, ok := classifySendOutcome(SendOutcome{Kind: SendOutcomeClarifyBody})
	if !ok || cat != NoDispatchUnclearIntent || text != NoDispatchBodyPromptText {
		t.Fatalf("ClarifyBody = %q,%q,%v", cat, text, ok)
	}
	if _, _, ok := classifySendOutcome(SendOutcome{Kind: SendOutcomeClarifyBody, Stale: true}); ok {
		t.Fatal("stale outcome must stay silent")
	}
	if _, _, ok := classifySendOutcome(SendOutcome{Kind: SendOutcomeDrafted}); ok {
		t.Fatal("drafted outcome must stay as it is")
	}
}

func TestNoSilentTurn_TalkingStaysCaptionOnly(t *testing.T) {
	// The user is talking (mic open) when the turn finishes: output is not
	// eligible, so the line is caption only.
	r := runNoSilentEvidenceTurn(t, &InputEvidence{Text: "what a nice day", Final: true, Source: "sim"}, func(sess *Session) {
		if err := sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: sess.epoch, Presence: PresenceTalking,
		}); err != nil {
			t.Fatalf("talking: %v", err)
		}
	})
	o := r.observe()
	if len(o.captions) != 1 || len(o.starts) != 0 || o.frames != 0 {
		t.Fatalf("captions=%+v starts=%d frames=%d, want one caption and no audio", o.captions, len(o.starts), o.frames)
	}
}

func TestClassifyNoPlanTurn_ObservedEvidence(t *testing.T) {
	final := &SealedEvidence{Final: true}
	cases := []struct {
		name string
		text string
		ev   *SealedEvidence
		want NoDispatchCategory
	}{
		{"known_limitation_project_count", "How many projects do I have?", nil, NoDispatchUnsupported},
		{"known_limitation_prior_answer", "What was the last thing you told me?", nil, NoDispatchUnsupported},
		{"unrecognized_words_stay_neutral", "What is the weather?", nil, NoDispatchNoAnswer},
		{"words_with_unavailable_evidence_stay_neutral", "What is the weather?", &SealedEvidence{Unavailable: true}, NoDispatchNoAnswer},
		{"bare_hesitation_is_unclear", "um uh", nil, NoDispatchUnclearIntent},
		{"hesitation_inside_a_request_is_not_a_fragment", "um what is the weather", nil, NoDispatchNoAnswer},
		{"unintelligible_final_evidence", "", final, NoDispatchUnclearIntent},
		{"unavailable_evidence_no_words", "", &SealedEvidence{Unavailable: true}, NoDispatchTemporaryFailure},
		{"conflicting_evidence_no_words", "", &SealedEvidence{Conflicting: true}, NoDispatchTemporaryFailure},
		{"canceled_evidence_no_words", "", &SealedEvidence{Canceled: true}, NoDispatchTemporaryFailure},
		{"no_input_no_evidence", "  ", nil, NoDispatchTemporaryFailure},
	}
	for _, tc := range cases {
		if got := classifyNoPlanTurn(noPlanTurnText(tc.text, tc.ev), tc.ev); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
	// Known limitations keep their specific truthful line; others never claim a
	// missing capability.
	if got := noDispatchText(NoDispatchUnsupported, "How many projects do I have?"); got != ProjectCountUnavailableText {
		t.Errorf("project count line = %q", got)
	}
	if got := noDispatchText(NoDispatchNoAnswer, "What is the weather?"); got != NoDispatchUnsupportedText {
		t.Errorf("weather line = %q", got)
	}
}

func TestNoSilentTurn_AmbiguousFragmentAndKnownLimitationTakeDistinctPaths(t *testing.T) {
	want := map[string]struct {
		cat  NoDispatchCategory
		text string
	}{
		"um uh":                        {NoDispatchUnclearIntent, NoDispatchUnclearIntentText},
		"What is the weather?":         {NoDispatchNoAnswer, NoDispatchUnsupportedText},
		"How many projects do I have?": {NoDispatchUnsupported, ProjectCountUnavailableText},
	}
	i := 0
	for words, w := range want {
		i++
		prov := &fixedPlanProvider{plan: ProviderPlan{}}
		sess, disp, ready := newDirectAnswersTestSession(t, prov, true)
		commitDirectTurn(t, sess, ready.Epoch, "utt_amb", "req_amb", words)
		if len(disp.SentDMs()) != 0 {
			t.Fatalf("%q: sent a DM", words)
		}
		var texts []string
		for _, m := range sess.OutboundMessages() {
			if c, ok := m.(CaptionUpdateMessage); ok {
				texts = append(texts, c.Text)
			}
		}
		if len(texts) != 1 || texts[0] != w.text {
			t.Fatalf("%q: captions = %q, want %q", words, texts, w.text)
		}
		found := false
		for _, ev := range sess.Timeline() {
			if ev.Kind == TimelineNoDispatch && ev.Detail == "utt_amb category="+string(w.cat) {
				found = true
			}
		}
		if !found {
			t.Fatalf("%q: timeline lacks category %q: %+v", words, w.cat, sess.Timeline())
		}
	}
}

func TestNoDispatch_RetryLineOffersNothing(t *testing.T) {
	if noDispatchOffersAgent(NoDispatchRetryText) {
		t.Fatal("the retry line must not arm an offer")
	}
	if local := noDispatchLocalSpeech(NoDispatchRetryText); local == nil {
		t.Fatal("retry line has no bundled audio")
	}
	if repliesRecognizable("", nil) || repliesRecognizable("", &SealedEvidence{Unavailable: true}) {
		t.Fatal("no words and no final evidence must not count as recognizable")
	}
	if !repliesRecognizable("", &SealedEvidence{Final: true}) || !repliesRecognizable("hello", nil) {
		t.Fatal("final evidence or words must count as recognizable")
	}
}
