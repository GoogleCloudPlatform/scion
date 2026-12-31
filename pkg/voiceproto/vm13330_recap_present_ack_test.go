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

// Private offline design validation suite for ptone/scion#13330 (c669a4c1).
// Compiled into pkg/voiceproto only via `go test -overlay`; never committed.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
)

func (e *vm13330Env) sendRecapPresented(epoch uint64, recapID, playbackID string, gen uint64) error {
	err := e.s.HandleRecapPresented(RecapPresentedMessage{
		V:          ProtocolVersion,
		Type:       TypeRecapPresented,
		Epoch:      epoch,
		RecapID:    recapID,
		PlaybackID: playbackID,
		Generation: gen,
	})
	e.s.DrainOutboundOrdered()
	return err
}

func TestVM13330_CommitOnce_ForegroundRecapPresented(t *testing.T) {
	e := newVM13330Env(t, true, true, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, CapabilityRecapPresentAckV1})
	ps, capMsg := e.startRecap()

	if got := e.s.FocusedAnswerSources(); len(got) != 0 {
		t.Fatalf("focus must be empty before recap.presented, got %+v", got)
	}

	// Valid foreground recap.presented commits [A, B, C] at 0 audio frames.
	if err := e.sendRecapPresented(e.epoch, capMsg.RecapID, ps.PlaybackID, ps.Generation); err != nil {
		t.Fatalf("HandleRecapPresented: %v", err)
	}
	if got := e.s.FocusedAnswerSources(); len(got) != 3 || got[0].MessageID != "A" || got[1].MessageID != "B" || got[2].MessageID != "C" {
		t.Fatalf("want focus [A B C], got %+v", got)
	}

	// Revoke B after commit, then send duplicate recap.presented AND EOF:
	// neither may revive B or overwrite the pruned slot.
	e.s.mu.Lock()
	e.s.pruneFocusedAgentsLocked(e.epoch, map[string]bool{"agent_bob": true})
	e.s.mu.Unlock()

	if err := e.sendRecapPresented(e.epoch, capMsg.RecapID, ps.PlaybackID, ps.Generation); err != nil {
		t.Fatalf("duplicate HandleRecapPresented: %v", err)
	}
	e.ackRecapCompleted(ps)

	second := e.say("the second one")
	if len(second.newQueries) != 0 || second.hasCaption("Mint") || second.hasCaption("Thyme") {
		t.Fatalf("duplicate ACK or EOF revived revoked slot B or shifted C: queries=%+v captions=%q", second.newQueries, second.captions)
	}
	third := e.say("the third one")
	if got := third.boundIDs(); len(got) != 1 || got[0] != "C" {
		t.Fatalf("expected 'third' to remain C, got %v captions=%q", got, third.captions)
	}
	if acks := e.s.DrainReplyAcks(); len(acks) != 0 {
		t.Fatalf("expected 0 reply played credit, got %+v", acks)
	}
}

func TestVM13330_CommitOnce_ForegroundRecapPresentedThenStop(t *testing.T) {
	e := newVM13330Env(t, true, true, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, CapabilityRecapPresentAckV1})
	ps, capMsg := e.startRecap()

	if err := e.sendRecapPresented(e.epoch, capMsg.RecapID, ps.PlaybackID, ps.Generation); err != nil {
		t.Fatalf("HandleRecapPresented: %v", err)
	}
	if err := e.s.HandleSessionCancel(SessionCancelMessage{
		V: ProtocolVersion, Type: TypeSessionCancel, Epoch: e.epoch,
		PlaybackID: ps.PlaybackID, Generation: ps.Generation, Reason: "user_stop",
	}); err != nil {
		t.Fatalf("HandleSessionCancel: %v", err)
	}
	e.s.DrainOutboundOrdered()

	second := e.say("the second one")
	if got := second.boundIDs(); len(got) != 1 || got[0] != "B" || !second.hasCaption("Mint") {
		t.Fatalf("confirmed interrupted recap should bind 'second' -> B; bound=%v captions=%q", got, second.captions)
	}
	if acks := e.s.DrainReplyAcks(); len(acks) != 0 {
		t.Fatalf("expected 0 reply played credit, got %+v", acks)
	}
}

func TestVM13330_CommitOnce_ValidatedEOFAndOlderPeer(t *testing.T) {
	t.Run("older_peer_interrupted_fails_closed", func(t *testing.T) {
		// Older peer: catchup_recap_v1 without recap_present_ack_v1.
		e := newVM13330Env(t, true, true, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1})
		if e.s.RecapPresentAckNegotiated() {
			t.Fatalf("older peer must not negotiate recap_present_ack_v1")
		}
		ps, capMsg := e.startRecap()

		if err := e.sendRecapPresented(e.epoch, capMsg.RecapID, ps.PlaybackID, ps.Generation); !errors.Is(err, ErrRecapPresentAckNotNegotiated) {
			t.Fatalf("want ErrRecapPresentAckNotNegotiated, got %v", err)
		}
		// Partial progress ack must NOT commit.
		if err := e.s.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: e.epoch,
			PlaybackID: ps.PlaybackID, Generation: ps.Generation,
			Seq: 0, Status: PlaybackAckProgress,
		}); err != nil {
			t.Fatalf("progress ack: %v", err)
		}
		if got := e.s.FocusedAnswerSources(); len(got) != 0 {
			t.Fatalf("partial progress must not commit focus, got %+v", got)
		}
		// Premature completed ack (seq != lastFrameIdx) must be rejected without committing.
		if err := e.s.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: e.epoch,
			PlaybackID: ps.PlaybackID, Generation: ps.Generation,
			Seq: 0, Status: PlaybackAckCompleted,
		}); err == nil {
			t.Fatalf("expected premature completed ack to fail")
		}
		if got := e.s.FocusedAnswerSources(); len(got) != 0 {
			t.Fatalf("premature completed ack must not commit focus, got %+v", got)
		}
		// Stop before EOF -> unconfirmed, clarify aloud with 0 reads.
		if err := e.s.HandleSessionCancel(SessionCancelMessage{
			V: ProtocolVersion, Type: TypeSessionCancel, Epoch: e.epoch,
			PlaybackID: ps.PlaybackID, Generation: ps.Generation, Reason: "user_stop",
		}); err != nil {
			t.Fatalf("cancel: %v", err)
		}
		e.s.DrainOutboundOrdered()
		out := e.say("the second one")
		if len(out.newQueries) != 0 || !out.hasCaption(RecallIncompleteRecapText) || out.frames == 0 {
			t.Fatalf("older peer interrupted recap must clarify aloud with 0 reads; queries=%d captions=%q frames=%d", len(out.newQueries), out.captions, out.frames)
		}
	})

	t.Run("older_peer_validated_eof_commits_once", func(t *testing.T) {
		e := newVM13330Env(t, false, true, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1})
		ps, _ := e.startRecap()
		e.ackRecapCompleted(ps)

		if got := e.s.FocusedAnswerSources(); len(got) != 3 || got[1].MessageID != "B" {
			t.Fatalf("validated EOF should commit [A B C], got %+v", got)
		}
		second := e.say("the second one")
		if got := second.boundIDs(); len(got) != 1 || got[0] != "B" {
			t.Fatalf("expected 'second' -> B after EOF, got %v", got)
		}
		if acks := e.s.DrainReplyAcks(); len(acks) != 0 {
			t.Fatalf("expected 0 reply played credit, got %+v", acks)
		}
	})
}

func TestVM13330_RejectWithoutSideEffects(t *testing.T) {
	e := newVM13330Env(t, true, true, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, CapabilityRecapPresentAckV1})
	ps, capMsg := e.startRecap()

	// Stale epoch.
	if err := e.sendRecapPresented(e.epoch+99, capMsg.RecapID, ps.PlaybackID, ps.Generation); err == nil {
		t.Fatalf("expected stale epoch error")
	}
	// Wrong recap_id, playback_id, generation.
	_ = e.sendRecapPresented(e.epoch, "recap_wrong", ps.PlaybackID, ps.Generation)
	_ = e.sendRecapPresented(e.epoch, capMsg.RecapID, "pb_wrong", ps.Generation)
	_ = e.sendRecapPresented(e.epoch, capMsg.RecapID, ps.PlaybackID, ps.Generation+1)
	if got := e.s.FocusedAnswerSources(); len(got) != 0 {
		t.Fatalf("mismatched tuple mutated focus: %+v", got)
	}

	// Hidden via activity.update(background, visible=false).
	visFalse := false
	if err := e.s.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: e.epoch,
		Presence: PresenceBackground, Visible: &visFalse,
	}); err != nil {
		t.Fatalf("hide: %v", err)
	}
	_ = e.sendRecapPresented(e.epoch, capMsg.RecapID, ps.PlaybackID, ps.Generation)
	if got := e.s.FocusedAnswerSources(); len(got) != 0 {
		t.Fatalf("hidden recap.presented mutated focus: %+v", got)
	}

	// Restore visibility, stop via playback.ack(interrupted), then send late recap.presented.
	visTrue := true
	_ = e.s.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: e.epoch,
		Presence: PresenceActive, Visible: &visTrue,
	})
	if err := e.s.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: e.epoch,
		PlaybackID: ps.PlaybackID, Generation: ps.Generation,
		Seq: 0, Status: PlaybackAckInterrupted,
	}); err != nil {
		t.Fatalf("interrupted ack: %v", err)
	}
	e.s.DrainOutboundOrdered()

	_ = e.sendRecapPresented(e.epoch, capMsg.RecapID, ps.PlaybackID, ps.Generation)
	if got := e.s.FocusedAnswerSources(); len(got) != 0 {
		t.Fatalf("late recap.presented after interruption mutated focus: %+v", got)
	}
}

func TestVM13330_ExplicitFocusAndNamedAnswerDuringPlayback(t *testing.T) {
	t.Run("explicit_card_focus_during_playback_blocks_late_ack_and_eof", func(t *testing.T) {
		e := newVM13330Env(t, true, true, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, CapabilityRecapPresentAckV1})
		ps, capMsg := e.startRecap()

		// User explicitly focuses D (restored/durable card) while recap is playing.
		if err := e.s.HandleFocusCardAction(context.Background(), CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: e.epoch,
			MessageID: "D", Action: CardActionFocus,
		}); err != nil {
			t.Fatalf("HandleFocusCardAction(D): %v", err)
		}
		e.s.DrainOutboundOrdered()

		// Late recap.presented AND late EOF must NOT overwrite D.
		if err := e.sendRecapPresented(e.epoch, capMsg.RecapID, ps.PlaybackID, ps.Generation); err != nil {
			t.Fatalf("late HandleRecapPresented: %v", err)
		}
		e.ackRecapCompleted(ps)

		got := e.s.FocusedAnswerSources()
		if len(got) != 1 || got[0].MessageID != "D" {
			t.Fatalf("late recap.presented/EOF overwrote explicit focus D: got %+v", got)
		}
	})

	t.Run("explicit_clear_focus_during_playback_blocks_late_ack_and_eof", func(t *testing.T) {
		e := newVM13330Env(t, true, true, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, CapabilityRecapPresentAckV1})
		ps, capMsg := e.startRecap()

		if err := e.s.HandleFocusCardAction(context.Background(), CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: e.epoch,
			Action: CardActionClearFocus,
		}); err != nil {
			t.Fatalf("clear_focus: %v", err)
		}
		e.s.DrainOutboundOrdered()

		_ = e.sendRecapPresented(e.epoch, capMsg.RecapID, ps.PlaybackID, ps.Generation)
		e.ackRecapCompleted(ps)

		if got := e.s.FocusedAnswerSources(); len(got) != 0 {
			t.Fatalf("late recap.presented/EOF resurrected focus after explicit clear: got %+v", got)
		}
	})

	t.Run("refused_explicit_focus_during_playback_blocks_late_ack_and_eof", func(t *testing.T) {
		e := newVM13330Env(t, true, true, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, CapabilityRecapPresentAckV1})
		ps, capMsg := e.startRecap()

		e.rec.mu.Lock()
		e.rec.revoked["agent_dee"] = true
		e.rec.mu.Unlock()
		if err := e.s.HandleFocusCardAction(context.Background(), CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: e.epoch,
			MessageID: "D", Action: CardActionFocus,
		}); err != nil {
			t.Fatalf("refused focus: %v", err)
		}
		e.s.DrainOutboundOrdered()

		_ = e.sendRecapPresented(e.epoch, capMsg.RecapID, ps.PlaybackID, ps.Generation)
		e.ackRecapCompleted(ps)

		if got := e.s.FocusedAnswerSources(); len(got) != 0 {
			t.Fatalf("late recap.presented/EOF overwrote refused focus: got %+v", got)
		}
	})

	t.Run("named_answer_during_playback_blocks_late_ack_and_eof", func(t *testing.T) {
		e := newVM13330Env(t, true, true, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, CapabilityRecapPresentAckV1})
		ps, capMsg := e.startRecap()

		// Simulate a named recall answer focusing D while recap is still active.
		e.s.mu.Lock()
		e.s.recordFocusedSourcesLocked("u_named", []recall.Fact{e.rec.byMsgID["D"]})
		e.s.mu.Unlock()

		_ = e.sendRecapPresented(e.epoch, capMsg.RecapID, ps.PlaybackID, ps.Generation)
		e.ackRecapCompleted(ps)

		got := e.s.FocusedAnswerSources()
		if len(got) != 1 || got[0].MessageID != "D" {
			t.Fatalf("late recap.presented/EOF overwrote named answer D: got %+v", got)
		}
	})
}

func TestVM13330_FreezeOrderAndPreserveUnavailablePositions_SpokenPlayAndRecall(t *testing.T) {
	e := newVM13330Env(t, true, true, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, CapabilityRecapPresentAckV1})
	ps, capMsg := e.startRecap()

	// Remove B from s.replies BEFORE recap.presented commits.
	e.s.mu.Lock()
	delete(e.s.replies, "B")
	e.s.mu.Unlock()

	if err := e.sendRecapPresented(e.epoch, capMsg.RecapID, ps.PlaybackID, ps.Generation); err != nil {
		t.Fatalf("HandleRecapPresented: %v", err)
	}

	// Check spokenPresented right after commit (before a subsequent recall turn
	// updates focus to C): placeholder at index 1 keeps "play the second one"
	// from shifting onto C.
	e.s.mu.Lock()
	entries := e.s.presentedEntriesLocked()
	e.s.mu.Unlock()
	if len(entries) != 3 || entries[0].MessageID != "A" || entries[1].MessageID != "" || entries[2].MessageID != "C" {
		t.Fatalf("spokenPresented must preserve unavailable slot at index 1; got %+v", entries)
	}

	// Recall ordinal: "second" must be unavailable (0 reads, never C); "third" must be C.
	second := e.say("the second one")
	if len(second.newQueries) != 0 || second.hasCaption("Thyme") {
		t.Fatalf("recall 'second' shifted to C: queries=%+v captions=%q", second.newQueries, second.captions)
	}
	third := e.say("the third one")
	if got := third.boundIDs(); len(got) != 1 || got[0] != "C" {
		t.Fatalf("recall 'third' must bind C, got %v", got)
	}
}

func TestVM13330_LifecycleAndIsolation(t *testing.T) {
	t.Run("mid_recap_hidden_to_visible_commits_on_foreground_ack", func(t *testing.T) {
		e := newVM13330Env(t, true, false, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, CapabilityRecapPresentAckV1})
		ps, capMsg := e.startRecap()

		// Rejected while hidden.
		_ = e.sendRecapPresented(e.epoch, capMsg.RecapID, ps.PlaybackID, ps.Generation)
		if got := e.s.FocusedAnswerSources(); len(got) != 0 {
			t.Fatalf("must not commit while hidden: %+v", got)
		}

		// User brings tab to foreground mid-recap -> recap.presented succeeds.
		visTrue := true
		if err := e.s.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: e.epoch,
			Presence: PresenceActive, Visible: &visTrue,
		}); err != nil {
			t.Fatalf("visible: %v", err)
		}
		if err := e.sendRecapPresented(e.epoch, capMsg.RecapID, ps.PlaybackID, ps.Generation); err != nil {
			t.Fatalf("HandleRecapPresented after visible: %v", err)
		}
		if got := e.s.FocusedAnswerSources(); len(got) != 3 {
			t.Fatalf("expected 3 focused sources after foreground ack, got %+v", got)
		}
	})

	t.Run("reconnect_and_same_socket_hello_reset_and_renegotiate", func(t *testing.T) {
		e := newVM13330Env(t, true, true, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, CapabilityRecapPresentAckV1})
		ps, capMsg := e.startRecap()
		oldEpoch := e.epoch

		// Same-socket session.hello without recap_present_ack_v1 (session takeover).
		ready, err := e.s.HandleHello(context.Background(), SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
			Audio: DefaultAudioFormat(), SessionID: "vs_13330", Visible: true, AudioReady: true,
			Capabilities: []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1},
		})
		if err != nil {
			t.Fatalf("same-socket HandleHello: %v", err)
		}
		e.epoch = ready.Epoch
		e.s.DrainOutboundOrdered()

		if ready.HasCapability(CapabilityRecapPresentAckV1) || e.s.RecapPresentAckNegotiated() {
			t.Fatalf("same-socket hello without cap must drop recap_present_ack_v1")
		}
		if err := e.sendRecapPresented(oldEpoch, capMsg.RecapID, ps.PlaybackID, ps.Generation); err == nil {
			t.Fatalf("old-epoch recap.presented must fail")
		}
		if err := e.sendRecapPresented(e.epoch, capMsg.RecapID, ps.PlaybackID, ps.Generation); !errors.Is(err, ErrRecapPresentAckNotNegotiated) {
			t.Fatalf("want ErrRecapPresentAckNotNegotiated after renegotiation, got %v", err)
		}

		// Disconnect + fresh reconnect with recap_present_ack_v1 -> late old tuple rejected without side effects.
		e.s.Disconnect()
		e.s.BeginTransportConnect()
		ready2, err := e.s.HandleHello(context.Background(), SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
			Audio: DefaultAudioFormat(), SessionID: "vs_13330", Visible: true, AudioReady: true,
			Capabilities: []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, CapabilityRecapPresentAckV1},
		})
		if err != nil {
			t.Fatalf("reconnect HandleHello: %v", err)
		}
		e.epoch = ready2.Epoch
		e.s.DrainOutboundOrdered()

		if !ready2.HasCapability(CapabilityRecapPresentAckV1) {
			t.Fatalf("reconnect hello must renegotiate recap_present_ack_v1")
		}
		_ = e.sendRecapPresented(e.epoch, capMsg.RecapID, ps.PlaybackID, ps.Generation)
		if got := e.s.FocusedAnswerSources(); len(got) != 0 {
			t.Fatalf("stale tuple on new epoch mutated focus: %+v", got)
		}
	})

	t.Run("prior_focus_is_fenced_and_never_resurrected", func(t *testing.T) {
		e := newVM13330Env(t, true, true, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, CapabilityRecapPresentAckV1})
		// Establish prior focus on D before recap starts.
		if err := e.s.HandleFocusCardAction(context.Background(), CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: e.epoch,
			MessageID: "D", Action: CardActionFocus,
		}); err != nil {
			t.Fatalf("focus D: %v", err)
		}
		e.s.DrainOutboundOrdered()

		ps, _ := e.startRecap()
		_ = e.s.HandleSessionCancel(SessionCancelMessage{
			V: ProtocolVersion, Type: TypeSessionCancel, Epoch: e.epoch,
			PlaybackID: ps.PlaybackID, Generation: ps.Generation, Reason: "user_stop",
		})
		e.s.DrainOutboundOrdered()

		for _, u := range []string{"the first one", "tell me more", "what exactly did it say"} {
			out := e.say(u)
			if len(out.newQueries) != 0 || out.hasCaption("Deck stain") {
				t.Fatalf("%q resurrected prior focus D: queries=%+v captions=%q", u, out.newQueries, out.captions)
			}
			if !out.hasCaption(RecallIncompleteRecapText) || out.frames == 0 {
				t.Fatalf("%q expected spoken clarification; captions=%q frames=%d", u, out.captions, out.frames)
			}
		}
	})
}

func TestVM13330_UnconfirmedInterruptedOrdinals_ZeroReadsAndIndependentExplicitAllowed(t *testing.T) {
	e := newVM13330Env(t, true, true, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, CapabilityRecapPresentAckV1})
	ps, _ := e.startRecap()
	if err := e.s.HandleSessionCancel(SessionCancelMessage{
		V: ProtocolVersion, Type: TypeSessionCancel, Epoch: e.epoch,
		PlaybackID: ps.PlaybackID, Generation: ps.Generation, Reason: "user_stop",
	}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	e.s.DrainOutboundOrdered()

	// Every unconfirmed ordinal (with or without speaker hint) and unqualified follow-up
	// clarifies aloud with 0 source reads.
	for _, u := range []string{
		"the first one",
		"the second one",
		"the last one",
		"tell me more",
		"what exactly did it say",
		"what did the second one from Bob say",
		"read the third one from Cam verbatim",
	} {
		out := e.say(u)
		if len(out.newQueries) != 0 {
			t.Fatalf("%q performed %d source reads (want 0)", u, len(out.newQueries))
		}
		if !out.hasCaption(RecallIncompleteRecapText) || out.frames == 0 {
			t.Fatalf("%q did not clarify aloud; captions=%q frames=%d", u, out.captions, out.frames)
		}
	}

	// Independent explicit requests still work normally.
	explicit := e.say("what did Bob say")
	if len(explicit.newQueries) == 0 || !explicit.hasCaption("Mint") {
		t.Fatalf("independent explicit request failed: queries=%d captions=%q", len(explicit.newQueries), explicit.captions)
	}
	exactExplicit := e.say("read Bob's reply verbatim")
	if len(exactExplicit.newQueries) == 0 || !exactExplicit.hasCaption("Mint") {
		t.Fatalf("independent explicit exact request failed: queries=%d captions=%q", len(exactExplicit.newQueries), exactExplicit.captions)
	}
}

func TestVM13330_Addendum_GroupedSameSenderMultiItemClarifiesAtEOF(t *testing.T) {
	e := newVM13330Env(t, true, true, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, CapabilityRecapPresentAckV1})
	approved := "Ann picked basil for the window and thyme for the border. Bob picked mint for the patio."
	gen := &replyrender.FakeGenerator{Provider: "sim", Model: "sim", Response: approved}
	e.s.SetReplyRenderer(replyrender.NewRenderer(replyrender.Config{Generator: gen, BudgetTokens: 10000}), "user_13330", true)

	mk := func(id, sender, agent, label, body string, mins int) IncomingReply {
		return IncomingReply{
			MessageID: id, SourceKey: "message:" + id, ReplyToMessageID: "req_" + id,
			Sender: sender, SenderAgentID: agent, Project: "yard", ProjectID: "pr_yard",
			Summary: body, FrameCount: 4, ParentVerified: true, ParentLabel: label,
			SensitivityChecked: true, CreatedAt: e.now.Add(-time.Duration(mins) * time.Minute),
		}
	}
	// Two items from Ann (merged into one group) + one from Bob -> ambiguous ordered slots.
	backlog := []IncomingReply{
		mk("A", "Ann", "agent_ann", "window", "Basil.", 3),
		mk("B", "Bob", "agent_bob", "patio", "Mint.", 2),
		mk("C", "Ann", "agent_ann", "border", "Thyme.", 1),
	}
	if err := e.s.DeliverInitialBacklog(context.Background(), backlog); err != nil {
		t.Fatalf("DeliverInitialBacklog: %v", err)
	}
	var ps PlaybackStartMessage
	var capMsg CaptionUpdateMessage
	for _, it := range e.s.DrainOutboundOrdered() {
		if m, ok := it.Message.(PlaybackStartMessage); ok && m.Kind == PlaybackKindCatchupRecap {
			ps = m
		}
		if m, ok := it.Message.(CaptionUpdateMessage); ok && m.RecapStatus == RecapStatusPlaying {
			capMsg = m
		}
	}
	if ps.PlaybackID == "" || capMsg.RecapID == "" {
		t.Fatalf("grouped recap did not start")
	}

	// Both foreground recap.presented AND validated EOF must refuse to commit
	// ambiguous grouped slots.
	if err := e.sendRecapPresented(e.epoch, capMsg.RecapID, ps.PlaybackID, ps.Generation); err != nil {
		t.Fatalf("HandleRecapPresented: %v", err)
	}
	if got := e.s.FocusedAnswerSources(); len(got) != 0 {
		t.Fatalf("grouped multi-item recap must not commit on recap.presented: %+v", got)
	}
	e.ackRecapCompleted(ps)
	if got := e.s.FocusedAnswerSources(); len(got) != 0 {
		t.Fatalf("grouped multi-item recap must not commit even at EOF: %+v", got)
	}

	// Ordinal after EOF clarifies aloud with 0 source reads and 0 played credit.
	out := e.say("the second one")
	if len(out.newQueries) != 0 || !out.hasCaption(RecallIncompleteRecapText) || out.frames == 0 {
		t.Fatalf("grouped recap at EOF must clarify aloud with 0 reads; queries=%d captions=%q frames=%d", len(out.newQueries), out.captions, out.frames)
	}
	if acks := e.s.DrainReplyAcks(); len(acks) != 0 {
		t.Fatalf("expected 0 reply played credit, got %+v", acks)
	}

	// Independent explicit request still works.
	explicit := e.say("what did Bob say")
	if len(explicit.newQueries) == 0 || !explicit.hasCaption("Mint") {
		t.Fatalf("independent explicit request failed: queries=%d captions=%q", len(explicit.newQueries), explicit.captions)
	}
}

func TestVM13330_Addendum_DroppedMergedAndProvenanceGuards(t *testing.T) {
	e := newVM13330Env(t, true, true, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, CapabilityRecapPresentAckV1})
	e.startRecap()

	goodCaption := "Ann picked basil for the window. Bob picked mint for the patio. Cam picked thyme for the border."
	goodIncluded := []string{"A", "B", "C"}
	goodBound := []string{"A", "B", "C"}
	goodProv := []replyrender.LinkedRecapProvenance{
		{MessageID: "A", SourceKey: "message:A", ReplyToMessageID: "req_A", SenderAgentID: "agent_ann"},
		{MessageID: "B", SourceKey: "message:B", ReplyToMessageID: "req_B", SenderAgentID: "agent_bob"},
		{MessageID: "C", SourceKey: "message:C", ReplyToMessageID: "req_C", SenderAgentID: "agent_cam"},
	}
	goodReq := CatchupRecapRequest{
		Groups: []CatchupRecapGroup{
			{Sender: "Ann", Project: "yard", Items: []CatchupRecapItem{{MessageID: "item_1", ParentLabel: "window", Body: "Basil."}}},
			{Sender: "Bob", Project: "yard", Items: []CatchupRecapItem{{MessageID: "item_2", ParentLabel: "patio", Body: "Mint."}}},
			{Sender: "Cam", Project: "yard", Items: []CatchupRecapItem{{MessageID: "item_3", ParentLabel: "border", Body: "Thyme."}}},
		},
	}

	e.s.mu.Lock()
	defer e.s.mu.Unlock()

	// 1. Matching 1-per-group ordered provenance + verified caption -> true.
	if !e.s.recapOrderedSlotsUnambiguousLocked(goodCaption, goodIncluded, goodBound, goodProv, goodReq) {
		t.Fatalf("expected valid 1-per-group ordered provenance to be unambiguous")
	}

	// 2. Count equality trap: len(Groups) == len(boundIDs) == 2, but group 0 merged 2 items and group 1 has 0.
	mergedReq := CatchupRecapRequest{
		Groups: []CatchupRecapGroup{
			{Sender: "Ann", Project: "yard", Items: []CatchupRecapItem{{MessageID: "item_1", Body: "Basil."}, {MessageID: "item_2", Body: "Mint."}}},
			{Sender: "Bob", Project: "yard", Items: nil},
		},
	}
	if e.s.recapOrderedSlotsUnambiguousLocked(goodCaption, []string{"A", "B"}, []string{"A", "B"}, goodProv[:2], mergedReq) {
		t.Fatalf("merged slot with equal group/bound count must be rejected")
	}

	// 3. Dropped slot: includedIDs has 3 items, boundIDs only has 2.
	if e.s.recapOrderedSlotsUnambiguousLocked("Ann picked basil for the window. Bob picked mint for the patio.", goodIncluded, []string{"A", "B"}, goodProv[:2], CatchupRecapRequest{Groups: goodReq.Groups[:2]}) {
		t.Fatalf("dropped slot (len(boundIDs) < len(includedIDs)) must be rejected")
	}

	// 4. Reordered group vs bound order (Groups[0] is B, boundIDs[0] is A).
	reorderedReq := CatchupRecapRequest{Groups: []CatchupRecapGroup{goodReq.Groups[1], goodReq.Groups[0], goodReq.Groups[2]}}
	if e.s.recapOrderedSlotsUnambiguousLocked(goodCaption, goodIncluded, goodBound, goodProv, reorderedReq) {
		t.Fatalf("reordered group vs bound order must be rejected")
	}

	// 5. Provenance mismatch (boundProvenance[1].MessageID != boundIDs[1]).
	badProv := append([]replyrender.LinkedRecapProvenance(nil), goodProv...)
	badProv[1].MessageID = "C"
	if e.s.recapOrderedSlotsUnambiguousLocked(goodCaption, goodIncluded, goodBound, badProv, goodReq) {
		t.Fatalf("mismatched provenance must be rejected")
	}

	// 6. Incomplete / unverified caption (omits Cam).
	if e.s.recapOrderedSlotsUnambiguousLocked("Ann picked basil for the window. Bob picked mint for the patio.", goodIncluded, goodBound, goodProv, goodReq) {
		t.Fatalf("incomplete caption missing a presented group must be rejected")
	}
}

func TestVM13330_Addendum_UnrecappedBacklogNeverBound(t *testing.T) {
	e := newVM13330Env(t, true, true, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, CapabilityRecapPresentAckV1})
	approved := "Ann picked basil for the window. Bob picked mint for the patio."
	gen := &replyrender.FakeGenerator{Provider: "sim", Model: "sim", Response: approved}
	e.s.SetReplyRenderer(replyrender.NewRenderer(replyrender.Config{Generator: gen, BudgetTokens: 10000}), "user_13330", true)

	backlog := []IncomingReply{
		{MessageID: "A", SourceKey: "message:A", ReplyToMessageID: "req_A", Sender: "Ann", SenderAgentID: "agent_ann", Project: "yard", ProjectID: "pr_yard", Summary: "Basil.", FrameCount: 4, ParentVerified: true, ParentLabel: "window", SensitivityChecked: true, CreatedAt: e.now.Add(-3 * time.Minute)},
		{MessageID: "B", SourceKey: "message:B", ReplyToMessageID: "req_B", Sender: "Bob", SenderAgentID: "agent_bob", Project: "yard", ProjectID: "pr_yard", Summary: "Mint.", FrameCount: 4, ParentVerified: true, ParentLabel: "patio", SensitivityChecked: true, CreatedAt: e.now.Add(-2 * time.Minute)},
		// Sensitive item U is in backlog but ineligible / unrecapped.
		{MessageID: "U", SourceKey: "message:U", ReplyToMessageID: "req_U", Sender: "Una", SenderAgentID: "agent_una", Project: "yard", ProjectID: "pr_yard", Summary: "Secret.", FrameCount: 4, ParentVerified: true, ParentLabel: "vault", Sensitive: true, SensitivityChecked: true, CreatedAt: e.now.Add(-1 * time.Minute)},
	}
	if err := e.s.DeliverInitialBacklog(context.Background(), backlog); err != nil {
		t.Fatalf("DeliverInitialBacklog: %v", err)
	}
	var ps PlaybackStartMessage
	var capMsg CaptionUpdateMessage
	for _, it := range e.s.DrainOutboundOrdered() {
		if m, ok := it.Message.(PlaybackStartMessage); ok && m.Kind == PlaybackKindCatchupRecap {
			ps = m
		}
		if m, ok := it.Message.(CaptionUpdateMessage); ok && m.RecapStatus == RecapStatusPlaying {
			capMsg = m
		}
	}
	if ps.PlaybackID == "" || capMsg.RecapID == "" {
		t.Fatalf("recap did not start")
	}

	if err := e.sendRecapPresented(e.epoch, capMsg.RecapID, ps.PlaybackID, ps.Generation); err != nil {
		t.Fatalf("HandleRecapPresented: %v", err)
	}

	got := e.s.FocusedAnswerSources()
	if len(got) != 2 || got[0].MessageID != "A" || got[1].MessageID != "B" {
		t.Fatalf("unrecapped backlog item U must never be bound; got %+v", got)
	}
	third := e.say("the third one")
	if len(third.newQueries) != 0 || third.hasCaption("Secret") {
		t.Fatalf("'third' must not bind unrecapped backlog item U: queries=%+v captions=%q", third.newQueries, third.captions)
	}
}
