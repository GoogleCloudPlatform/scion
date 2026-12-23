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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// offerTestProvider wraps SimProvider with programmable per-call transcript,
// error, and optional gate hooks so tests can exercise suppressed offers,
// faithful spoken offers, mid-synthesis dismissals, and concurrent arrivals.
type offerTestProvider struct {
	*SimProvider
	mu            sync.Mutex
	transcriptFn  func(ctx context.Context, refID, text string) (string, error)
	offerHook     func(ctx context.Context, refID, text string)
	offerSynthCnt int
	allSynthRefs  []string
}

func (p *offerTestProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, format AudioFormat, frameCount int) ([][]byte, string, error) {
	p.mu.Lock()
	p.allSynthRefs = append(p.allSynthRefs, refID)
	isOffer := SynthesisPurposeFromContext(ctx) == SynthesisPurposeOffer
	if isOffer {
		p.offerSynthCnt++
	}
	hook := p.offerHook
	fn := p.transcriptFn
	p.mu.Unlock()

	if isOffer && hook != nil {
		hook(ctx, refID, text)
	}
	if fn != nil {
		tr, err := fn(ctx, refID, text)
		if err != nil {
			return nil, "", err
		}
		frames, serr := p.SynthesizeSpeech(ctx, refID, text, format, frameCount)
		return frames, tr, serr
	}
	frames, err := p.SynthesizeSpeech(ctx, refID, text, format, frameCount)
	return frames, text, err
}

func (p *offerTestProvider) offerCalls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.offerSynthCnt
}

func newOfferTestSession(t *testing.T, prov Provider, caps ...string) (*Session, uint64) {
	t.Helper()
	disp := NewSimDispatcher(defaultTestAgents())
	sess := NewSession(prov, disp, SessionConfig{
		SessionID:          "vs_offer_01",
		CreditWindowFrames: DefaultCreditWindowFrames,
		IdleTimeout:        30 * time.Second,
		Clock:              newFakeClock().Now,
	})
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V:                     ProtocolVersion,
		Type:                  TypeSessionHello,
		ClientKind:            ClientKindWeb,
		Audio:                 DefaultAudioFormat(),
		RequestedCreditWindow: DefaultCreditWindowFrames,
		Capabilities:          caps,
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	return sess, ready.Epoch
}

func triggerCatchupOfferAfterReturn(t *testing.T, sess *Session, sim *SimProvider, epoch uint64, backlogIDs ...string) {
	t.Helper()
	ctx := context.Background()
	sim.RegisterUtteranceRoute("red build", ProviderToolCall{TargetHint: "build-red", ProjectHint: "red"})
	if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceAway,
	}); err != nil {
		t.Fatalf("set away: %v", err)
	}
	for _, id := range backlogIDs {
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: id, Sender: "build-red", Project: "red", Summary: "Pending update " + id, FrameCount: 4,
		}); err != nil {
			t.Fatalf("deliver backlog %s: %v", id, err)
		}
	}
	if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceActive,
	}); err != nil {
		t.Fatalf("return active: %v", err)
	}
	runCommittedTurn(t, sess, epoch, "utt_cu", 1, "req_cu", "Ask red build for status")
}

func completePlayback(t *testing.T, sess *Session, epoch uint64, pb PlaybackStartMessage) {
	t.Helper()
	if err := sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
		V:          ProtocolVersion,
		Type:       TypePlaybackAck,
		Epoch:      epoch,
		PlaybackID: pb.PlaybackID,
		Generation: pb.Generation,
		Seq:        int64(pb.TotalFrames - 1),
		Status:     PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("complete playback %s (%s): %v", pb.PlaybackID, pb.Kind, err)
	}
}

func TestOfferVerification_CatchupSuppressesInventedAssentAndAdversarialOutput(t *testing.T) {
	cases := []struct {
		name       string
		trFn       func(ctx context.Context, refID, text string) (string, error)
		wantReason string
	}{
		{
			name: "invented_assent_answering_offer",
			trFn: func(ctx context.Context, _, text string) (string, error) {
				if SynthesisPurposeFromContext(ctx) == SynthesisPurposeOffer {
					return "Yes, let's hear them now.", nil
				}
				return text, nil
			},
			wantReason: "offer_transcript_mismatch",
		},
		{
			name: "adversarial_internal_yes_insertion",
			trFn: func(ctx context.Context, _, text string) (string, error) {
				if SynthesisPurposeFromContext(ctx) == SynthesisPurposeOffer {
					return "You have 2 replies waiting. Yes, select a reply to play it.", nil
				}
				return text, nil
			},
			wantReason: "offer_transcript_mismatch",
		},
		{
			name: "missing_transcript",
			trFn: func(ctx context.Context, _, text string) (string, error) {
				if SynthesisPurposeFromContext(ctx) == SynthesisPurposeOffer {
					return "", nil
				}
				return text, nil
			},
			wantReason: "offer_transcript_missing",
		},
		{
			name: "partial_transcript",
			trFn: func(ctx context.Context, _, text string) (string, error) {
				if SynthesisPurposeFromContext(ctx) == SynthesisPurposeOffer {
					return "You have 2 replies waiting.", nil
				}
				return text, nil
			},
			wantReason: "offer_transcript_partial",
		},
		{
			name: "dense_uuid_transcript",
			trFn: func(ctx context.Context, _, text string) (string, error) {
				if SynthesisPurposeFromContext(ctx) == SynthesisPurposeOffer {
					return text + " 3f2a9c1e-8b4d-4e6f-9a7b-1c2d3e4f5a6b", nil
				}
				return text, nil
			},
			wantReason: "offer_transcript_dense",
		},
		{
			name: "provider_synthesis_error",
			trFn: func(ctx context.Context, _, text string) (string, error) {
				if SynthesisPurposeFromContext(ctx) == SynthesisPurposeOffer {
					return "", errors.New("provider synthesis unavailable")
				}
				return text, nil
			},
			wantReason: "offer_speech_synthesis_failed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sim := NewSimProvider()
			prov := &offerTestProvider{SimProvider: sim, transcriptFn: tc.trFn}
			sess, epoch := newOfferTestSession(t, prov, CapabilityOfferStatusV1)
			triggerCatchupOfferAfterReturn(t, sess, sim, epoch, "b1", "b2")

			receiptPB := lastPlaybackStart(t, sess.OutboundMessages())
			if receiptPB.Kind != PlaybackKindReceipt {
				t.Fatalf("expected receipt playback, got %+v", receiptPB)
			}
			msgsBefore := len(sess.OutboundMessages())
			framesBefore := len(sess.OutboundFrames())
			toolCallsBefore := sim.ToolCallsCreated()

			completePlayback(t, sess, epoch, receiptPB)

			newMsgs := sess.OutboundMessages()[msgsBefore:]
			newFrames := sess.OutboundFrames()[framesBefore:]
			if len(newFrames) != 0 {
				t.Fatalf("expected 0 audio frames on suppressed catch-up offer, got %d", len(newFrames))
			}
			if sim.ToolCallsCreated() != toolCallsBefore {
				t.Fatalf("suppressed offer must trigger 0 dispatches")
			}
			if acks := sess.DrainReplyAcks(); len(acks) != 0 {
				t.Fatalf("suppressed offer must produce 0 reply acks, got %+v", acks)
			}
			var fallback *CaptionUpdateMessage
			for _, m := range newMsgs {
				switch msg := m.(type) {
				case PlaybackStartMessage:
					t.Fatalf("expected 0 playback.start on suppressed offer, got %+v", msg)
				case SessionErrorMessage:
					t.Fatalf("expected 0 session.error on suppressed offer, got %+v", msg)
				case ReplyCardMessage:
					if msg.PlaybackState == CardPlaybackSpeechFailed {
						t.Fatalf("suppressed offer must never emit reply.card(speech_failed): %+v", msg)
					}
				case CaptionUpdateMessage:
					cp := msg
					fallback = &cp
				}
			}
			if fallback == nil {
				t.Fatalf("expected quiet fallback caption.update")
			}
			wantText := "You have 2 replies waiting. Select a reply to play it."
			if fallback.Text != wantText || fallback.PlaybackID != "" || fallback.Generation != 0 {
				t.Fatalf("unexpected fallback caption: %+v", fallback)
			}
			if fallback.OfferKind != PlaybackKindCatchupOffer || !slices.Equal(fallback.MessageIDs, []string{"b1", "b2"}) {
				t.Fatalf("fallback offer metadata = (%q, %v), want (catchup_offer, [b1 b2])", fallback.OfferKind, fallback.MessageIDs)
			}
			for _, id := range []string{"b1", "b2"} {
				rec, ok := sess.Reply(id)
				if !ok || rec.Completed || !rec.AwaitExplicitSelection || rec.PlaybackState == CardPlaybackSpeechFailed {
					t.Fatalf("backlog %s altered unexpectedly: %+v", id, rec)
				}
			}
			foundReason := false
			for _, ev := range sess.Timeline() {
				if ev.Kind == TimelineSpeechFailed && ev.Detail == tc.wantReason {
					foundReason = true
				}
			}
			if !foundReason {
				t.Fatalf("expected TimelineSpeechFailed detail %q, timeline=%+v", tc.wantReason, sess.Timeline())
			}
			if prov.offerCalls() != 1 {
				t.Fatalf("offer synthesis calls = %d, want 1 (no retry)", prov.offerCalls())
			}
		})
	}
}

func TestOfferVerification_RemainderSuppressesInventedAssentAndWrongSender(t *testing.T) {
	cases := []struct {
		name string
		tr   string
	}{
		{"invented_assent", "Sure, let's listen to the rest right now."},
		{"changed_sender_name", "Playback paused. Select Play to hear the reply from build blue again."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			sim := NewSimProvider()
			prov := &offerTestProvider{
				SimProvider: sim,
				transcriptFn: func(ctx context.Context, _, text string) (string, error) {
					if SynthesisPurposeFromContext(ctx) == SynthesisPurposeOffer {
						return tc.tr, nil
					}
					return text, nil
				},
			}
			sess, epoch := newOfferTestSession(t, prov, CapabilityOfferStatusV1)
			if err := sess.DeliverDelayedReply(ctx, IncomingReply{
				MessageID: "r1", Sender: "build-red", Project: "red", Summary: "First reply.", FrameCount: 6,
			}); err != nil {
				t.Fatalf("deliver r1: %v", err)
			}
			if err := sess.DeliverDelayedReply(ctx, IncomingReply{
				MessageID: "r2", Sender: "build-blue", Project: "blue", Summary: "Second reply.", FrameCount: 4,
			}); err != nil {
				t.Fatalf("deliver r2: %v", err)
			}
			if err := sess.HandleCardAction(ctx, CardActionMessage{
				V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch, MessageID: "r2", Action: CardActionSelected,
			}); err != nil {
				t.Fatalf("select r2: %v", err)
			}
			pb2 := lastPlaybackStart(t, sess.OutboundMessages())
			msgsBefore := len(sess.OutboundMessages())
			framesBefore := len(sess.OutboundFrames())

			completePlayback(t, sess, epoch, pb2)

			newMsgs := sess.OutboundMessages()[msgsBefore:]
			newFrames := sess.OutboundFrames()[framesBefore:]
			if len(newFrames) != 0 {
				t.Fatalf("expected 0 audio frames on suppressed remainder offer, got %d", len(newFrames))
			}
			var fallback *CaptionUpdateMessage
			for _, m := range newMsgs {
				switch msg := m.(type) {
				case PlaybackStartMessage:
					t.Fatalf("expected 0 playback.start on suppressed remainder offer, got %+v", msg)
				case SessionErrorMessage:
					t.Fatalf("expected 0 session.error on suppressed remainder offer, got %+v", msg)
				case CaptionUpdateMessage:
					cp := msg
					fallback = &cp
				}
			}
			wantText := "Playback paused. Select Play to hear the reply from build red again."
			if fallback == nil || fallback.Text != wantText || fallback.OfferKind != PlaybackKindRemainderOffer || !slices.Equal(fallback.MessageIDs, []string{"r1"}) {
				t.Fatalf("unexpected remainder fallback caption: %+v", fallback)
			}
			rec1, _ := sess.Reply("r1")
			if rec1.Completed || !rec1.AwaitExplicitSelection || !rec1.HasRemainder || rec1.PlaybackState == CardPlaybackSpeechFailed {
				t.Fatalf("interrupted reply r1 altered unexpectedly: %+v", rec1)
			}
		})
	}
}

func TestOfferVerification_PositiveControlsAndSenderSanitization(t *testing.T) {
	t.Run("catchup_spoken_number_word_passes", func(t *testing.T) {
		sim := NewSimProvider()
		prov := &offerTestProvider{
			SimProvider: sim,
			transcriptFn: func(ctx context.Context, _, text string) (string, error) {
				if SynthesisPurposeFromContext(ctx) == SynthesisPurposeOffer {
					return "You have two replies waiting. Select a reply to play it.", nil
				}
				return text, nil
			},
		}
		sess, epoch := newOfferTestSession(t, prov, CapabilityOfferStatusV1)
		triggerCatchupOfferAfterReturn(t, sess, sim, epoch, "b1", "b2")
		receiptPB := lastPlaybackStart(t, sess.OutboundMessages())
		msgsBefore := len(sess.OutboundMessages())
		framesBefore := len(sess.OutboundFrames())

		completePlayback(t, sess, epoch, receiptPB)

		offerPB := lastPlaybackStart(t, sess.OutboundMessages()[msgsBefore:])
		if offerPB.Kind != PlaybackKindCatchupOffer || !slices.Equal(offerPB.MessageIDs, []string{"b1", "b2"}) {
			t.Fatalf("unexpected offer playback: %+v", offerPB)
		}
		if len(sess.OutboundFrames()) <= framesBefore {
			t.Fatalf("expected verified offer audio frames")
		}
		var capMsg *CaptionUpdateMessage
		for _, m := range sess.OutboundMessages()[msgsBefore:] {
			if c, ok := m.(CaptionUpdateMessage); ok {
				cp := c
				capMsg = &cp
			}
		}
		if capMsg == nil || capMsg.OfferKind != PlaybackKindCatchupOffer || !slices.Equal(capMsg.MessageIDs, []string{"b1", "b2"}) || capMsg.PlaybackID != offerPB.PlaybackID {
			t.Fatalf("unexpected spoken offer caption: %+v", capMsg)
		}
	})

	t.Run("remainder_uuid_sender_falls_back_to_generic_copy", func(t *testing.T) {
		ctx := context.Background()
		sim := NewSimProvider()
		prov := &offerTestProvider{SimProvider: sim}
		sess, epoch := newOfferTestSession(t, prov, CapabilityOfferStatusV1)
		_ = sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "r1", Sender: "3f2a9c1e-8b4d-4e6f-9a7b-1c2d3e4f5a6b", Project: "red", Summary: "First reply.", FrameCount: 6,
		})
		_ = sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "r2", Sender: "build-blue", Project: "blue", Summary: "Second reply.", FrameCount: 4,
		})
		_ = sess.HandleCardAction(ctx, CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch, MessageID: "r2", Action: CardActionSelected,
		})
		pb2 := lastPlaybackStart(t, sess.OutboundMessages())
		msgsBefore := len(sess.OutboundMessages())
		completePlayback(t, sess, epoch, pb2)

		offerPB := lastPlaybackStart(t, sess.OutboundMessages()[msgsBefore:])
		if offerPB.Kind != PlaybackKindRemainderOffer {
			t.Fatalf("expected remainder_offer, got %+v", offerPB)
		}
		var capMsg *CaptionUpdateMessage
		for _, m := range sess.OutboundMessages()[msgsBefore:] {
			if c, ok := m.(CaptionUpdateMessage); ok {
				cp := c
				capMsg = &cp
			}
		}
		want := "Playback paused. Select Play to hear the reply again."
		if capMsg == nil || capMsg.Text != want {
			t.Fatalf("caption = %+v, want %q", capMsg, want)
		}
	})
}

func TestOfferVerification_UnverifiedProviderCheckedFalseSuppressesOfferAudio(t *testing.T) {
	// Raw SimProvider does not implement TranscriptSynthesizer -> checked == false.
	sim := NewSimProvider()
	sess, epoch := newOfferTestSession(t, sim, CapabilityOfferStatusV1)
	triggerCatchupOfferAfterReturn(t, sess, sim, epoch, "b1")
	receiptPB := lastPlaybackStart(t, sess.OutboundMessages())
	msgsBefore := len(sess.OutboundMessages())
	framesBefore := len(sess.OutboundFrames())

	completePlayback(t, sess, epoch, receiptPB)

	if len(sess.OutboundFrames()) != framesBefore {
		t.Fatalf("checked==false provider must emit 0 offer frames, got %d", len(sess.OutboundFrames())-framesBefore)
	}
	for _, m := range sess.OutboundMessages()[msgsBefore:] {
		if pb, ok := m.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindCatchupOffer {
			t.Fatalf("checked==false provider must not start offer playback: %+v", pb)
		}
	}
	foundUnverified := false
	for _, ev := range sess.Timeline() {
		if ev.Kind == TimelineSpeechFailed && ev.Detail == "offer_transcript_unverified" {
			foundUnverified = true
		}
	}
	if !foundUnverified {
		t.Fatalf("expected offer_transcript_unverified timeline event")
	}
}

func TestOfferStatusV1_MixedVersionCompatibilityAndValidation(t *testing.T) {
	// Strict legacy v1 struct without offer_status_v1 / offer_kind / message_ids.
	type legacyReady struct {
		V                  int         `json:"v"`
		Type               MessageType `json:"type"`
		SessionID          string      `json:"session_id"`
		Epoch              uint64      `json:"epoch"`
		Audio              AudioFormat `json:"audio"`
		CreditWindowFrames int         `json:"credit_window_frames"`
		IdleTimeoutMs      int         `json:"idle_timeout_ms"`
		PendingCount       int         `json:"pending_count"`
		Reconciled         bool        `json:"reconciled"`
		ResumeFromSeq      int64       `json:"resume_from_seq,omitempty"`
		AutoTurns          bool        `json:"auto_turns,omitempty"`
	}
	type legacyCaption struct {
		V           int            `json:"v"`
		Type        MessageType    `json:"type"`
		Epoch       uint64         `json:"epoch"`
		Speaker     CaptionSpeaker `json:"speaker"`
		SpanID      string         `json:"span_id"`
		Seq         uint64         `json:"seq"`
		Text        string         `json:"text"`
		Final       bool           `json:"final"`
		Interrupted bool           `json:"interrupted,omitempty"`
		PlaybackID  string         `json:"playback_id,omitempty"`
		Generation  uint64         `json:"generation,omitempty"`
		RequestID   string         `json:"request_id,omitempty"`
		UtteranceID string         `json:"utterance_id,omitempty"`
	}

	t.Run("legacy_client_without_offer_status_v1_decodes_strictly", func(t *testing.T) {
		sim := NewSimProvider()
		prov := &offerTestProvider{
			SimProvider: sim,
			transcriptFn: func(ctx context.Context, _, text string) (string, error) {
				if SynthesisPurposeFromContext(ctx) == SynthesisPurposeOffer {
					return "Yes, play it.", nil // trigger suppressed fallback
				}
				return text, nil
			},
		}
		// Connect WITHOUT CapabilityOfferStatusV1.
		sess, epoch := newOfferTestSession(t, prov)
		for _, m := range sess.OutboundMessages() {
			if ready, ok := m.(SessionReadyMessage); ok {
				if ready.OfferStatusV1 {
					t.Fatalf("OfferStatusV1 must be false when not negotiated")
				}
				raw, err := json.Marshal(ready)
				if err != nil {
					t.Fatalf("marshal ready: %v", err)
				}
				dec := json.NewDecoder(bytes.NewReader(raw))
				dec.DisallowUnknownFields()
				var lr legacyReady
				if err := dec.Decode(&lr); err != nil {
					t.Fatalf("legacy strict decoder rejected session.ready: %v (%s)", err, raw)
				}
			}
		}

		triggerCatchupOfferAfterReturn(t, sess, sim, epoch, "b1")
		receiptPB := lastPlaybackStart(t, sess.OutboundMessages())
		msgsBefore := len(sess.OutboundMessages())
		completePlayback(t, sess, epoch, receiptPB)

		sawCaption := false
		for _, m := range sess.OutboundMessages()[msgsBefore:] {
			if capMsg, ok := m.(CaptionUpdateMessage); ok {
				sawCaption = true
				if capMsg.OfferKind != "" || len(capMsg.MessageIDs) != 0 {
					t.Fatalf("legacy client must not receive offer_kind/message_ids: %+v", capMsg)
				}
				raw, err := json.Marshal(capMsg)
				if err != nil {
					t.Fatalf("marshal caption: %v", err)
				}
				dec := json.NewDecoder(bytes.NewReader(raw))
				dec.DisallowUnknownFields()
				var lc legacyCaption
				if err := dec.Decode(&lc); err != nil {
					t.Fatalf("legacy strict decoder rejected caption.update: %v (%s)", err, raw)
				}
			}
		}
		if !sawCaption {
			t.Fatalf("expected fallback caption.update for legacy client")
		}
	})

	t.Run("caption_update_validation", func(t *testing.T) {
		base := CaptionUpdateMessage{
			V: ProtocolVersion, Type: TypeCaptionUpdate, Epoch: 1,
			Speaker: CaptionSpeakerAssistant, SpanID: "cap_1", Seq: 1, Text: "ok", Final: true,
		}
		badKind := base
		badKind.OfferKind = PlaybackKindReply
		if err := badKind.Validate(); err == nil {
			t.Fatalf("expected invalid offer_kind to fail Validate()")
		}
		emptyID := base
		emptyID.OfferKind = PlaybackKindCatchupOffer
		emptyID.MessageIDs = []string{""}
		if err := emptyID.Validate(); err == nil {
			t.Fatalf("expected empty message_ids entry to fail Validate()")
		}
		tooMany := base
		tooMany.OfferKind = PlaybackKindCatchupOffer
		tooMany.MessageIDs = make([]string, MaxCursorIDs+1)
		for i := range tooMany.MessageIDs {
			tooMany.MessageIDs[i] = "m"
		}
		if err := tooMany.Validate(); err == nil {
			t.Fatalf("expected message_ids > MaxCursorIDs to fail Validate()")
		}
	})
}

func TestOfferRevalidation_MidSynthesisShrinkageAndFullDismissal(t *testing.T) {
	t.Run("2_to_1_shrinkage_discards_stale_audio_and_emits_singular_fallback", func(t *testing.T) {
		ctx := context.Background()
		sim := NewSimProvider()
		entered := make(chan struct{})
		release := make(chan struct{})
		prov := &offerTestProvider{
			SimProvider: sim,
			offerHook: func(ctx context.Context, _, _ string) {
				close(entered)
				<-release
			},
		}
		sess, epoch := newOfferTestSession(t, prov, CapabilityOfferStatusV1)
		triggerCatchupOfferAfterReturn(t, sess, sim, epoch, "b1", "b2")
		receiptPB := lastPlaybackStart(t, sess.OutboundMessages())
		msgsBefore := len(sess.OutboundMessages())
		framesBefore := len(sess.OutboundFrames())

		done := make(chan error, 1)
		go func() {
			done <- sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
				V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
				PlaybackID: receiptPB.PlaybackID, Generation: receiptPB.Generation,
				Seq: int64(receiptPB.TotalFrames - 1), Status: PlaybackAckCompleted,
			})
		}()

		<-entered
		// Dismiss 1 of 2 offered cards mid-synthesis.
		if err := sess.HandleCardAction(ctx, CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch, MessageID: "b1", Action: CardActionDismissed,
		}); err != nil {
			t.Fatalf("dismiss b1: %v", err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("HandlePlaybackAck: %v", err)
		}

		if len(sess.OutboundFrames()) != framesBefore {
			t.Fatalf("stale 2-reply audio must be discarded (0 frames), got %d", len(sess.OutboundFrames())-framesBefore)
		}
		if prov.offerCalls() != 1 {
			t.Fatalf("must not retry offer synthesis on count shrinkage, calls=%d", prov.offerCalls())
		}
		var fallback *CaptionUpdateMessage
		for _, m := range sess.OutboundMessages()[msgsBefore:] {
			switch msg := m.(type) {
			case PlaybackStartMessage:
				t.Fatalf("expected 0 playback.start on stale-count discard, got %+v", msg)
			case CaptionUpdateMessage:
				cp := msg
				fallback = &cp
			}
		}
		want := "You have 1 reply waiting. Select a reply to play it."
		if fallback == nil || fallback.Text != want || !slices.Equal(fallback.MessageIDs, []string{"b2"}) {
			t.Fatalf("unexpected recomputed singular fallback: %+v", fallback)
		}
	})

	t.Run("1_to_0_full_dismissal_clears_silently_and_drains_fresh_reply", func(t *testing.T) {
		ctx := context.Background()
		sim := NewSimProvider()
		entered := make(chan struct{})
		release := make(chan struct{})
		prov := &offerTestProvider{
			SimProvider: sim,
			offerHook: func(ctx context.Context, _, _ string) {
				close(entered)
				<-release
			},
		}
		sess, epoch := newOfferTestSession(t, prov, CapabilityOfferStatusV1)
		triggerCatchupOfferAfterReturn(t, sess, sim, epoch, "b1")
		receiptPB := lastPlaybackStart(t, sess.OutboundMessages())
		msgsBefore := len(sess.OutboundMessages())

		done := make(chan error, 1)
		go func() {
			done <- sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
				V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
				PlaybackID: receiptPB.PlaybackID, Generation: receiptPB.Generation,
				Seq: int64(receiptPB.TotalFrames - 1), Status: PlaybackAckCompleted,
			})
		}()

		<-entered
		// Dismiss the sole offered card AND deliver a fresh reply while synthesis is in flight.
		if err := sess.HandleCardAction(ctx, CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch, MessageID: "b1", Action: CardActionDismissed,
		}); err != nil {
			t.Fatalf("dismiss b1: %v", err)
		}
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "r_fresh", Sender: "build-blue", Project: "blue", Summary: "Fresh update.", FrameCount: 4,
		}); err != nil {
			t.Fatalf("deliver r_fresh: %v", err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("HandlePlaybackAck: %v", err)
		}

		var sawOfferCaption, sawFreshPlay bool
		for _, m := range sess.OutboundMessages()[msgsBefore:] {
			switch msg := m.(type) {
			case CaptionUpdateMessage:
				if msg.OfferKind == PlaybackKindCatchupOffer || strings.Contains(msg.Text, "waiting") {
					sawOfferCaption = true
				}
			case PlaybackStartMessage:
				if msg.Kind == PlaybackKindCatchupOffer {
					t.Fatalf("must not play dismissed catchup offer: %+v", msg)
				}
				if msg.Kind == PlaybackKindReply && slices.Equal(msg.MessageIDs, []string{"r_fresh"}) {
					sawFreshPlay = true
				}
			}
		}
		if sawOfferCaption {
			t.Fatalf("1->0 dismissal must emit 0 fallback captions")
		}
		if !sawFreshPlay {
			t.Fatalf("expected r_fresh to drain and play after 1->0 offer dismissal")
		}
	})
}

func TestFreshReplyQueueDrain_AllThreeArrivalTimings(t *testing.T) {
	t.Run("timing_1a_before_receipt_ends_fresh_first_then_deferred_catchup", func(t *testing.T) {
		for _, suppressOffer := range []bool{false, true} {
			name := "successful_offer"
			if suppressOffer {
				name = "suppressed_offer"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				sim := NewSimProvider()
				prov := &offerTestProvider{
					SimProvider: sim,
					transcriptFn: func(ctx context.Context, _, text string) (string, error) {
						if suppressOffer && SynthesisPurposeFromContext(ctx) == SynthesisPurposeOffer {
							return "Yes, play them now.", nil
						}
						return text, nil
					},
				}
				sess, epoch := newOfferTestSession(t, prov, CapabilityOfferStatusV1)
				triggerCatchupOfferAfterReturn(t, sess, sim, epoch, "b1", "b2")
				receiptPB := lastPlaybackStart(t, sess.OutboundMessages())

				// Fresh reply arrives BEFORE receipt ends.
				if err := sess.DeliverDelayedReply(ctx, IncomingReply{
					MessageID: "r_fresh", Sender: "build-blue", Project: "blue", Summary: "Fresh reply arrived.", FrameCount: 4,
				}); err != nil {
					t.Fatalf("deliver r_fresh: %v", err)
				}

				msgsBeforeReceiptAck := len(sess.OutboundMessages())
				completePlayback(t, sess, epoch, receiptPB)

				// Strict ordering: r_fresh MUST play BEFORE any catch-up offer synthesis begins.
				if prov.offerCalls() != 0 {
					t.Fatalf("catch-up offer synthesis must not start before prioritized fresh reply plays, offerCalls=%d", prov.offerCalls())
				}
				freshPB := lastPlaybackStart(t, sess.OutboundMessages()[msgsBeforeReceiptAck:])
				if freshPB.Kind != PlaybackKindReply || !slices.Equal(freshPB.MessageIDs, []string{"r_fresh"}) {
					t.Fatalf("expected r_fresh reply playback immediately after receipt, got %+v", freshPB)
				}

				// When r_fresh finishes (without another user turn), deferred catch-up offer runs for [b1, b2] ONLY.
				msgsBeforeFreshAck := len(sess.OutboundMessages())
				completePlayback(t, sess, epoch, freshPB)

				if prov.offerCalls() != 1 {
					t.Fatalf("expected 1 deferred catch-up offer synthesis after r_fresh completed, got %d", prov.offerCalls())
				}
				var offerStart *PlaybackStartMessage
				var offerCap *CaptionUpdateMessage
				for _, m := range sess.OutboundMessages()[msgsBeforeFreshAck:] {
					switch msg := m.(type) {
					case PlaybackStartMessage:
						if msg.Kind == PlaybackKindCatchupOffer {
							cp := msg
							offerStart = &cp
						}
					case CaptionUpdateMessage:
						if msg.OfferKind == PlaybackKindCatchupOffer {
							cp := msg
							offerCap = &cp
						}
					}
				}
				if suppressOffer {
					if offerStart != nil {
						t.Fatalf("suppressed offer must not emit playback.start: %+v", offerStart)
					}
				} else {
					if offerStart == nil || !slices.Equal(offerStart.MessageIDs, []string{"b1", "b2"}) {
						t.Fatalf("expected deferred catchup_offer for [b1 b2], got %+v", offerStart)
					}
				}
				if offerCap == nil || offerCap.Text != "You have 2 replies waiting. Select a reply to play it." || !slices.Equal(offerCap.MessageIDs, []string{"b1", "b2"}) {
					t.Fatalf("unexpected deferred catchup caption: %+v", offerCap)
				}
				for _, id := range []string{"b1", "b2"} {
					rec, _ := sess.Reply(id)
					if rec.Completed || !rec.AwaitExplicitSelection {
						t.Fatalf("backlog %s must remain selectable: %+v", id, rec)
					}
				}
			})
		}
	})

	t.Run("timing_1b_only_older_item_dismissed_during_receipt_zero_empty_offer", func(t *testing.T) {
		ctx := context.Background()
		sim := NewSimProvider()
		prov := &offerTestProvider{SimProvider: sim}
		sess, epoch := newOfferTestSession(t, prov, CapabilityOfferStatusV1)
		triggerCatchupOfferAfterReturn(t, sess, sim, epoch, "b1")
		receiptPB := lastPlaybackStart(t, sess.OutboundMessages())

		// Dismiss the only older item while receipt is active, and deliver a fresh reply.
		if err := sess.HandleCardAction(ctx, CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch, MessageID: "b1", Action: CardActionDismissed,
		}); err != nil {
			t.Fatalf("dismiss b1: %v", err)
		}
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "r_fresh", Sender: "build-blue", Project: "blue", Summary: "Fresh reply.", FrameCount: 4,
		}); err != nil {
			t.Fatalf("deliver r_fresh: %v", err)
		}

		msgsBefore := len(sess.OutboundMessages())
		completePlayback(t, sess, epoch, receiptPB)
		freshPB := lastPlaybackStart(t, sess.OutboundMessages()[msgsBefore:])
		if freshPB.Kind != PlaybackKindReply || !slices.Equal(freshPB.MessageIDs, []string{"r_fresh"}) {
			t.Fatalf("expected r_fresh to play immediately, got %+v", freshPB)
		}
		completePlayback(t, sess, epoch, freshPB)

		if prov.offerCalls() != 0 {
			t.Fatalf("expected 0 offer synthesis calls when sole backlog item was dismissed, got %d", prov.offerCalls())
		}
		for _, m := range sess.OutboundMessages()[msgsBefore:] {
			if c, ok := m.(CaptionUpdateMessage); ok && c.OfferKind != "" {
				t.Fatalf("expected 0 empty offer captions, got %+v", c)
			}
		}
	})

	t.Run("timing_2_during_offer_synthesis_catchup_and_remainder", func(t *testing.T) {
		for _, isRemainder := range []bool{false, true} {
			for _, suppressOffer := range []bool{false, true} {
				name := "catchup"
				if isRemainder {
					name = "remainder"
				}
				if suppressOffer {
					name += "_suppressed"
				} else {
					name += "_successful"
				}
				t.Run(name, func(t *testing.T) {
					ctx := context.Background()
					sim := NewSimProvider()
					entered := make(chan struct{})
					release := make(chan struct{})
					prov := &offerTestProvider{
						SimProvider: sim,
						offerHook: func(ctx context.Context, _, _ string) {
							close(entered)
							<-release
						},
						transcriptFn: func(ctx context.Context, _, text string) (string, error) {
							if suppressOffer && SynthesisPurposeFromContext(ctx) == SynthesisPurposeOffer {
								return "Yes, play it now.", nil
							}
							return text, nil
						},
					}
					sess, epoch := newOfferTestSession(t, prov, CapabilityOfferStatusV1)
					var triggerPB PlaybackStartMessage
					if !isRemainder {
						triggerCatchupOfferAfterReturn(t, sess, sim, epoch, "b1")
						triggerPB = lastPlaybackStart(t, sess.OutboundMessages())
					} else {
						_ = sess.DeliverDelayedReply(ctx, IncomingReply{
							MessageID: "b1", Sender: "build-red", Project: "red", Summary: "Interrupted reply.", FrameCount: 6,
						})
						_ = sess.DeliverDelayedReply(ctx, IncomingReply{
							MessageID: "r_sel", Sender: "build-blue", Project: "blue", Summary: "Selected reply.", FrameCount: 4,
						})
						_ = sess.HandleCardAction(ctx, CardActionMessage{
							V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch, MessageID: "r_sel", Action: CardActionSelected,
						})
						triggerPB = lastPlaybackStart(t, sess.OutboundMessages())
					}

					msgsBefore := len(sess.OutboundMessages())
					done := make(chan error, 1)
					go func() {
						done <- sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
							V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
							PlaybackID: triggerPB.PlaybackID, Generation: triggerPB.Generation,
							Seq: int64(triggerPB.TotalFrames - 1), Status: PlaybackAckCompleted,
						})
					}()

					<-entered
					if err := sess.DeliverDelayedReply(ctx, IncomingReply{
						MessageID: "r_new", Sender: "build-blue", Project: "blue", Summary: "New arrival during synth.", FrameCount: 4,
					}); err != nil {
						t.Fatalf("deliver r_new: %v", err)
					}
					close(release)
					if err := <-done; err != nil {
						t.Fatalf("HandlePlaybackAck: %v", err)
					}

					if !suppressOffer {
						offerPB := lastPlaybackStart(t, sess.OutboundMessages()[msgsBefore:])
						wantKind := PlaybackKindCatchupOffer
						if isRemainder {
							wantKind = PlaybackKindRemainderOffer
						}
						if offerPB.Kind != wantKind {
							t.Fatalf("expected %s first, got %+v", wantKind, offerPB)
						}
						completePlayback(t, sess, epoch, offerPB)
					}

					// r_new must now be playing (exactly once), while b1 stays untouched.
					freshPlays := 0
					for _, m := range sess.OutboundMessages()[msgsBefore:] {
						if pb, ok := m.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindReply && slices.Equal(pb.MessageIDs, []string{"r_new"}) {
							freshPlays++
						}
					}
					if freshPlays != 1 {
						t.Fatalf("expected r_new to play exactly once, got %d", freshPlays)
					}
					b1, _ := sess.Reply("b1")
					if b1.Completed || !b1.AwaitExplicitSelection {
						t.Fatalf("b1 must stay held awaiting selection: %+v", b1)
					}
				})
			}
		}
	})

	t.Run("timing_3_during_offer_playback_drains_on_completion", func(t *testing.T) {
		ctx := context.Background()
		sim := NewSimProvider()
		prov := &offerTestProvider{SimProvider: sim}
		sess, epoch := newOfferTestSession(t, prov, CapabilityOfferStatusV1)
		triggerCatchupOfferAfterReturn(t, sess, sim, epoch, "b1")
		receiptPB := lastPlaybackStart(t, sess.OutboundMessages())
		completePlayback(t, sess, epoch, receiptPB)

		offerPB := lastPlaybackStart(t, sess.OutboundMessages())
		if offerPB.Kind != PlaybackKindCatchupOffer {
			t.Fatalf("expected catchup_offer active, got %+v", offerPB)
		}

		// Fresh reply arrives while offer is actively playing.
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "r_during_pb", Sender: "build-blue", Project: "blue", Summary: "Arrived during offer playback.", FrameCount: 4,
		}); err != nil {
			t.Fatalf("deliver r_during_pb: %v", err)
		}

		msgsBeforeOfferAck := len(sess.OutboundMessages())
		completePlayback(t, sess, epoch, offerPB)

		freshPB := lastPlaybackStart(t, sess.OutboundMessages()[msgsBeforeOfferAck:])
		if freshPB.Kind != PlaybackKindReply || !slices.Equal(freshPB.MessageIDs, []string{"r_during_pb"}) {
			t.Fatalf("expected r_during_pb to drain after offer playback completed, got %+v", freshPB)
		}
		b1, _ := sess.Reply("b1")
		if b1.Completed || !b1.AwaitExplicitSelection {
			t.Fatalf("b1 must remain held: %+v", b1)
		}
	})

	t.Run("timing_1a_fresh_speech_failed_still_triggers_deferred_catchup", func(t *testing.T) {
		ctx := context.Background()
		sim := NewSimProvider()
		prov := &offerTestProvider{
			SimProvider: sim,
			transcriptFn: func(ctx context.Context, refID, text string) (string, error) {
				if refID == "r_fresh_fail" {
					return "completely wrong transcript", nil
				}
				return text, nil
			},
		}
		sess, epoch := newOfferTestSession(t, prov, CapabilityOfferStatusV1)
		triggerCatchupOfferAfterReturn(t, sess, sim, epoch, "b1")
		receiptPB := lastPlaybackStart(t, sess.OutboundMessages())

		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "r_fresh_fail", Sender: "build-blue", Project: "blue", Summary: "Fresh reply fails speech.", FrameCount: 4,
		}); err != nil {
			t.Fatalf("deliver r_fresh_fail: %v", err)
		}

		msgsBefore := len(sess.OutboundMessages())
		completePlayback(t, sess, epoch, receiptPB)

		recFresh, _ := sess.Reply("r_fresh_fail")
		if recFresh.PlaybackState != CardPlaybackSpeechFailed {
			t.Fatalf("expected r_fresh_fail to be CardPlaybackSpeechFailed, got %+v", recFresh)
		}
		offerPB := lastPlaybackStart(t, sess.OutboundMessages()[msgsBefore:])
		if offerPB.Kind != PlaybackKindCatchupOffer || !slices.Equal(offerPB.MessageIDs, []string{"b1"}) {
			t.Fatalf("expected deferred catchup_offer for [b1] after r_fresh_fail, got %+v", offerPB)
		}
	})

	t.Run("timing_3_respects_away_and_manual_play_during_offer", func(t *testing.T) {
		ctx := context.Background()
		sim := NewSimProvider()
		prov := &offerTestProvider{SimProvider: sim}
		sess, epoch := newOfferTestSession(t, prov, CapabilityOfferStatusV1)
		triggerCatchupOfferAfterReturn(t, sess, sim, epoch, "b1")
		receiptPB := lastPlaybackStart(t, sess.OutboundMessages())
		completePlayback(t, sess, epoch, receiptPB)

		offerPB := lastPlaybackStart(t, sess.OutboundMessages())
		if offerPB.Kind != PlaybackKindCatchupOffer {
			t.Fatalf("expected catchup_offer active, got %+v", offerPB)
		}
		// Fresh reply arrives during offer playback.
		_ = sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "r_fresh", Sender: "build-blue", Project: "blue", Summary: "Fresh update.", FrameCount: 4,
		})
		// User manually selects b1 during offer playback -> plays b1 immediately, r_fresh waits until b1 completes.
		msgsBeforeSelect := len(sess.OutboundMessages())
		if err := sess.HandleCardAction(ctx, CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch, MessageID: "b1", Action: CardActionSelected,
		}); err != nil {
			t.Fatalf("select b1: %v", err)
		}
		pbB1 := lastPlaybackStart(t, sess.OutboundMessages()[msgsBeforeSelect:])
		if pbB1.Kind != PlaybackKindReply || !slices.Equal(pbB1.MessageIDs, []string{"b1"}) {
			t.Fatalf("expected manual Play to start b1 immediately, got %+v", pbB1)
		}
		// User goes away during b1 -> cancels playback and emits zero audio for r_fresh while away.
		framesBeforeAway := len(sess.OutboundFrames())
		if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceAway,
		}); err != nil {
			t.Fatalf("set away: %v", err)
		}
		if len(sess.OutboundFrames()) != framesBeforeAway {
			t.Fatalf("expected 0 audio frames after going away")
		}
	})
}
