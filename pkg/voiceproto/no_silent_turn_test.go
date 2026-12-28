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
	prov := NewSimProvider()
	prov.RegisterUtteranceRouteWithEvidence("route_ns", ProviderToolCall{TargetHint: "build", ProjectHint: "atlas", Body: "the test passed"}, ev)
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
