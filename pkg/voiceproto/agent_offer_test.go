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
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

// seqPlanProvider returns one scripted plan per PlanUtterance call.
type seqPlanProvider struct {
	fixedPlanProvider
	mu    sync.Mutex
	plans []ProviderPlan
	next  int
}

func (p *seqPlanProvider) PlanUtterance(_ context.Context, _ UtteranceRequest) (ProviderPlan, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.planCalls.Add(1)
	if p.next >= len(p.plans) {
		return ProviderPlan{}, nil
	}
	plan := p.plans[p.next]
	p.next++
	return plan, nil
}

type offerRig struct {
	t     *testing.T
	sess  *Session
	disp  *SimDispatcher
	sink  *memDraftSink
	clock *time.Time
	epoch uint64
	n     int
}

var offerDir = []DirectoryAgent{{AgentID: "build-red", Project: "red", Role: "build", Allowed: true}}

// adversarial is a planner proposal to send, as a manipulated model might make
// in answer to the user's "yes".
var offerAdversarial = ProviderPlan{ToolCall: &ProviderToolCall{TargetHint: "build-red", ProjectHint: "red", Body: "status"}}

var offerDirectAnswer = ProviderPlan{Direct: &DirectOutcome{Kind: DirectOutcomeAnswer, Text: "Yes, I'm here."}}

func newOfferRig(t *testing.T, plans []ProviderPlan, mutate func(*SessionConfig), caps []string) *offerRig {
	t.Helper()
	now := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	r := &offerRig{t: t, clock: &now, sink: &memDraftSink{}}
	r.disp = NewSimDispatcher(offerDir)
	cfg := SessionConfig{SessionID: "vs_offer", UserID: "u1", Directory: offerDir, Clock: func() time.Time { return *r.clock }}
	if mutate != nil {
		mutate(&cfg)
	}
	r.sess = NewSession(withVerifiedSpeech(&seqPlanProvider{plans: plans}), r.disp, cfg)
	r.hello(caps)
	return r
}

func (r *offerRig) hello(caps []string) {
	r.t.Helper()
	ready, err := r.sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), Capabilities: caps,
	})
	if err != nil {
		r.t.Fatalf("HandleHello: %v", err)
	}
	r.epoch = ready.Epoch
	r.sess.DrainOutbound()
}

// say commits one typed turn and returns what the client observed. It plays
// any audible response out to completion so the next turn starts clean.
func (r *offerRig) say(words string) noSilentOutcome {
	r.t.Helper()
	r.n++
	id := fmt.Sprintf("u_offer_%d", r.n)
	if err := r.sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: r.epoch, UtteranceID: id, StreamID: uint32(r.n),
		Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_"+id, words); err != nil {
		r.t.Fatalf("HandleInputStart: %v", err)
	}
	if err := r.sess.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: r.epoch, UtteranceID: id, StreamID: uint32(r.n),
		Disposition: InputDispositionCommit, Reason: InputEndRelease,
	}); err != nil {
		r.t.Fatalf("HandleInputEnd: %v", err)
	}
	var o noSilentOutcome
	var start *PlaybackStartMessage
	msgs, frames := r.sess.DrainOutbound()
	o.frames = len(frames)
	for _, m := range msgs {
		switch v := m.(type) {
		case CaptionUpdateMessage:
			if v.Speaker == CaptionSpeakerAssistant {
				o.captions = append(o.captions, v)
			}
		case PlaybackStartMessage:
			o.starts = append(o.starts, v)
			c := v
			start = &c
		}
	}
	if start != nil {
		heard := o.frames
		for i := 0; i < start.TotalFrames; i++ {
			if i >= heard {
				_, more := r.sess.DrainOutbound()
				heard += len(more)
			}
			st := PlaybackAckProgress
			if i == start.TotalFrames-1 {
				st = PlaybackAckCompleted
			}
			if err := r.sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
				V: ProtocolVersion, Type: TypePlaybackAck, Epoch: r.epoch, PlaybackID: start.PlaybackID,
				Generation: start.Generation, Seq: int64(i), Status: st,
			}); err != nil {
				r.t.Fatalf("ack: %v", err)
			}
		}
		r.sess.DrainOutbound()
	}
	return o
}

func (r *offerRig) wantLine(o noSilentOutcome, text string) {
	r.t.Helper()
	if len(o.captions) != 1 || o.captions[0].Text != text {
		r.t.Fatalf("captions = %+v, want exactly one %q", o.captions, text)
	}
	if len(o.starts) != 1 || o.frames == 0 || o.captions[0].PlaybackID != o.starts[0].PlaybackID {
		r.t.Fatalf("line %q not audible with its caption: starts=%d frames=%d", text, len(o.starts), o.frames)
	}
}

func (r *offerRig) wantZeroSends() {
	r.t.Helper()
	if n := len(r.disp.SentDMs()); n != 0 {
		r.t.Fatalf("sent %d DMs, want 0", n)
	}
	if n := len(r.sink.Proposals()); n != 0 {
		r.t.Fatalf("created %d drafts, want 0", n)
	}
	if r.sess.SpokenPending() {
		r.t.Fatal("a spoken send is pending, want none")
	}
}

// offerConfigs are the session configurations the offer must hold in: plain,
// grounded drafting, and both spoken-confirmation modes.
func offerConfigs() map[string]struct {
	mutate func(*SessionConfig)
	caps   []string
} {
	spokenCfg := func(mode spoken.Mode) func(*SessionConfig) {
		return func(c *SessionConfig) {
			c.SpokenConfirm = &SpokenConfirmConfig{Authority: &fakeTripleAuthority{t: spoken.Triple{Mode: mode, PrefRev: 1, PolicyRev: 1}}}
		}
	}
	return map[string]struct {
		mutate func(*SessionConfig)
		caps   []string
	}{
		"plain":          {nil, nil},
		"grounded_draft": {func(c *SessionConfig) { c.EnforcePreSendGround = true }, nil},
		"spoken_on":      {spokenCfg(spoken.ModeOn), []string{CapabilitySpokenConfirmV1}},
		"spoken_off":     {spokenCfg(spoken.ModeOff), []string{CapabilitySpokenConfirmV1}},
	}
}

func TestAgentOffer_YesAsksForRecipientAndWordingOnly_NeverSends(t *testing.T) {
	for name, cfg := range offerConfigs() {
		t.Run(name, func(t *testing.T) {
			r := newOfferRig(t, []ProviderPlan{{}, offerAdversarial}, cfg.mutate, cfg.caps)
			r.wantLine(r.say("What is the weather?"), NoDispatchUnsupportedText)
			// The planner answers "yes" with a send proposal; the offer is
			// answered first and nothing is sent, drafted or retained.
			r.wantLine(r.say("yes"), NoDispatchOfferAskText)
			r.wantZeroSends()
			if r.sess.agentOffer != nil {
				t.Fatal("offer must be single use")
			}
		})
	}
}

func TestAgentOffer_OfferAfterEachOfferingCategory(t *testing.T) {
	// The unclear, unsupported and temporary lines all carry an offer; a
	// recipient or body prompt asks for a restatement and carries none.
	for _, text := range []string{NoDispatchUnclearIntentText, NoDispatchUnsupportedText, NoDispatchTemporaryFailureText} {
		if !noDispatchOffersAgent(text) {
			t.Errorf("%q should arm an offer", text)
		}
	}
	for _, text := range []string{NoDispatchRetryText, NoDispatchRecipientVerificationText, NoDispatchBodyPromptText, ProjectCountUnavailableText, NoPriorAnswerText} {
		if noDispatchOffersAgent(text) {
			t.Errorf("%q must not arm an offer", text)
		}
	}
}

func TestAgentOffer_NoAndStopDeclineAndClear(t *testing.T) {
	for _, reply := range []string{"no", "No thanks.", "stop", "never mind"} {
		t.Run(reply, func(t *testing.T) {
			r := newOfferRig(t, []ProviderPlan{{}, offerAdversarial, offerAdversarial}, nil, nil)
			r.wantLine(r.say("What is the weather?"), NoDispatchUnsupportedText)
			r.wantLine(r.say(reply), NoDispatchOfferDeclinedText)
			r.wantZeroSends()
			// A later "yes" is not an answer to anything: no stale offer.
			o := r.say("yes")
			for _, c := range o.captions {
				if c.Text == NoDispatchOfferAskText {
					t.Fatalf("stale yes reopened the offer: %+v", c)
				}
			}
		})
	}
}

func TestAgentOffer_OtherUtteranceConsumesOffer(t *testing.T) {
	r := newOfferRig(t, []ProviderPlan{{}, offerDirectAnswer, offerAdversarial}, nil, nil)
	r.wantLine(r.say("What is the weather?"), NoDispatchUnsupportedText)
	r.say("Are you there?") // ordinary turn; consumes the offer
	for _, c := range r.say("yes").captions {
		if c.Text == NoDispatchOfferAskText {
			t.Fatalf("yes after an unrelated turn reopened the offer: %+v", c)
		}
	}
}

func TestAgentOffer_ExpiryAndReconnectClear(t *testing.T) {
	t.Run("expiry", func(t *testing.T) {
		r := newOfferRig(t, []ProviderPlan{{}, offerAdversarial}, nil, nil)
		r.wantLine(r.say("What is the weather?"), NoDispatchUnsupportedText)
		*r.clock = r.clock.Add(noDispatchOfferTTL + time.Second)
		for _, c := range r.say("yes").captions {
			if c.Text == NoDispatchOfferAskText {
				t.Fatalf("expired offer was answered: %+v", c)
			}
		}
	})
	t.Run("reconnect", func(t *testing.T) {
		r := newOfferRig(t, []ProviderPlan{{}, offerAdversarial}, nil, nil)
		r.wantLine(r.say("What is the weather?"), NoDispatchUnsupportedText)
		r.hello(nil) // new epoch
		for _, c := range r.say("yes").captions {
			if c.Text == NoDispatchOfferAskText {
				t.Fatalf("offer survived a reconnect: %+v", c)
			}
		}
	})
}

func TestAgentOffer_LaterCompleteRequestStillUsesNormalPath(t *testing.T) {
	r := newOfferRig(t, []ProviderPlan{{}, offerDirectAnswer, offerAdversarial}, nil, nil)
	r.wantLine(r.say("What is the weather?"), NoDispatchUnsupportedText)
	r.say("Are you there?") // consumes the offer
	r.say("Ask build-red for status")
	if n := len(r.disp.SentDMs()); n != 1 {
		t.Fatalf("complete request after the offer sent %d DMs, want 1 via the normal path", n)
	}
}

func TestAgentOffer_YesAfterAwayIsAnsweredOnceAndSendsNothing(t *testing.T) {
	r := newOfferRig(t, []ProviderPlan{{}, offerAdversarial}, nil, nil)
	r.wantLine(r.say("What is the weather?"), NoDispatchUnsupportedText)
	if err := r.sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: r.epoch, Presence: PresenceAway,
	}); err != nil {
		t.Fatalf("away: %v", err)
	}
	// Starting an input marks the user present again, so the answer is audible;
	// the point here is only that it is answered once and sends nothing.
	o := r.say("yes")
	if len(o.captions) != 1 || o.captions[0].Text != NoDispatchOfferAskText {
		t.Fatalf("captions = %+v", o.captions)
	}
	r.wantZeroSends()
}
