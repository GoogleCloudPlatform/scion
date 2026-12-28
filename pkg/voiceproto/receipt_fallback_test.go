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
	"errors"
	"fmt"
	"net"
	"testing"
)

type receiptFn = func(context.Context, string, ToolResultMessage) (SpokenResponse, error)

type receiptFallbackHarness struct {
	sess  *Session
	disp  *stubDispatcher
	epoch uint64
	// Provider call counters (single-goroutine tests; no locking needed).
	planCalls, receiptCalls, synthCalls int
}

func newReceiptFallbackHarness(t *testing.T, outcome ToolOutcome, mk func(*receiptFallbackHarness) receiptFn, receiptSynthErr error) *receiptFallbackHarness {
	t.Helper()
	h := &receiptFallbackHarness{}
	h.disp = &stubDispatcher{
		dispatchFn: func(_ context.Context, req DispatchRequest) (DispatchReceipt, error) {
			rec := DispatchReceipt{RequestID: req.RequestID, Outcome: outcome, Recipient: "build-red", Project: "red"}
			if outcome == ToolOutcomeAccepted {
				rec.MessageID = "msg_synthetic_1"
			} else {
				rec.Reason = "not allowed"
			}
			return rec, nil
		},
	}
	prov := &stubProvider{
		planFn: func(_ context.Context, req UtteranceRequest) (ProviderPlan, error) {
			h.planCalls++
			return ProviderPlan{ToolCall: &ProviderToolCall{
				ProviderToolCallID: "call_1", RequestID: req.RequestID,
				TargetHint: "build-red", ProjectHint: "red", Body: "status",
			}}, nil
		},
		receiptFn: func(ctx context.Context, id string, r ToolResultMessage) (SpokenResponse, error) {
			h.receiptCalls++
			return mk(h)(ctx, id, r)
		},
		synthFn: func(_ context.Context, refID, text string, format AudioFormat, frameCount int) ([][]byte, error) {
			h.synthCalls++
			if text == "cue" {
				return [][]byte{make([]byte, format.BytesPerFrame())}, nil
			}
			if receiptSynthErr != nil && refID == "req_fb" {
				return nil, receiptSynthErr
			}
			if frameCount <= 0 {
				frameCount = 1
			}
			frames := make([][]byte, frameCount)
			for i := range frames {
				frames[i] = make([]byte, format.BytesPerFrame())
			}
			return frames, nil
		},
	}
	h.sess = NewSession(prov, h.disp, SessionConfig{SessionID: "vs_fallback", Clock: newFakeClock().Now})
	ready, err := h.sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("hello: %v", err)
	}
	h.epoch = ready.Epoch
	return h
}

func (h *receiptFallbackHarness) turn(t *testing.T, utt string, stream uint32, req string) error {
	t.Helper()
	if err := h.sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: h.epoch, UtteranceID: utt,
		StreamID: stream, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, req, "status please"); err != nil {
		t.Fatalf("input.start: %v", err)
	}
	return h.sess.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: h.epoch, UtteranceID: utt,
		StreamID: stream, Disposition: InputDispositionCommit, Reason: InputEndRelease,
	})
}

type fallbackCounts struct {
	errors, cues, receipts, replies, fallbackCaptions int
	// unavailable counts display-only "Audio unavailable." status spans.
	unavailable int
}

func countFallback(msgs []Message) fallbackCounts {
	var c fallbackCounts
	for _, m := range msgs {
		switch msg := m.(type) {
		case SessionErrorMessage:
			c.errors++
		case PlaybackStartMessage:
			switch msg.Kind {
			case PlaybackKindCue:
				c.cues++
			case PlaybackKindReceipt:
				c.receipts++
			case PlaybackKindReply:
				c.replies++
			}
		case CaptionUpdateMessage:
			switch msg.Text {
			case ReceiptFallbackCaption:
				c.fallbackCaptions++
			case AudioUnavailableText:
				c.unavailable++
			}
		}
	}
	return c
}

func spokenOK(_ *receiptFallbackHarness) receiptFn {
	return func(context.Context, string, ToolResultMessage) (SpokenResponse, error) {
		return SpokenResponse{Text: "Sent to build-red in project red.", FrameCount: 2}, nil
	}
}

func failReceipt(err error) func(*receiptFallbackHarness) receiptFn {
	return func(*receiptFallbackHarness) receiptFn {
		return func(context.Context, string, ToolResultMessage) (SpokenResponse, error) {
			return SpokenResponse{}, err
		}
	}
}

func TestReceiptFallback_HandledCasesSpeakOnceWithNoCue(t *testing.T) {
	// The wrapped markers stand in for the adapter's refined errors; each wraps
	// the package-level sentinel the session recognises.
	audioMissing := fmt.Errorf("%w: audio_missing marker", ErrSpeechUnavailable)
	suppressed := fmt.Errorf("%w: invariant_suppressed marker", ErrSpeechUnavailable)

	cases := []struct {
		name      string
		receipt   func(*receiptFallbackHarness) receiptFn
		synthErr  error
		wantCause error
	}{
		{name: "audio_missing", receipt: spokenOK, synthErr: audioMissing, wantCause: audioMissing},
		{name: "invariant_suppressed", receipt: spokenOK, synthErr: suppressed, wantCause: suppressed},
		{
			name:      "unexpected_tool_call",
			receipt:   failReceipt(fmt.Errorf("receipt tool call: %w", ErrUnexpectedToolCall)),
			wantCause: ErrUnexpectedToolCall,
		},
		{
			name: "empty_receipt",
			receipt: func(*receiptFallbackHarness) receiptFn {
				return func(context.Context, string, ToolResultMessage) (SpokenResponse, error) {
					return SpokenResponse{Text: "  "}, nil
				}
			},
			wantCause: ErrEmptyReceiptResponse,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newReceiptFallbackHarness(t, ToolOutcomeAccepted, tc.receipt, tc.synthErr)
			err := h.turn(t, "u1", 1, "req_fb")

			var stageErr *ProviderStageError
			if !errors.As(err, &stageErr) || !stageErr.Handled {
				t.Fatalf("err = %v, want handled ProviderStageError", err)
			}
			if !errors.Is(err, tc.wantCause) {
				t.Fatalf("error chain lost cause %v: %v", tc.wantCause, err)
			}
			c := countFallback(h.sess.OutboundMessages())
			if c.errors != 0 {
				t.Fatalf("session.error frames = %d, want 0", c.errors)
			}
			if c.unavailable != 1 || c.fallbackCaptions != 1 || c.cues != 0 || c.receipts != 0 {
				t.Fatalf("status/captions/cues/receipts = %d/%d/%d/%d, want 1/1/0/0", c.unavailable, c.fallbackCaptions, c.cues, c.receipts)
			}
			if h.disp.calls != 1 {
				t.Fatalf("dispatch calls = %d, want exactly 1", h.disp.calls)
			}
			tr := findToolResult(t, h.sess.OutboundMessages(), "req_fb")
			if tr.Outcome != ToolOutcomeAccepted || tr.MessageID != "msg_synthetic_1" {
				t.Fatalf("tool.result = %+v", tr)
			}

			// Session stays open; a later authoritative reply plays audibly and
			// is not marked speech-failed.
			if err := h.sess.DeliverDelayedReply(context.Background(), IncomingReply{
				MessageID: "reply_1", Sender: "build-red", Project: "red", Summary: "Done.", FrameCount: 4,
			}); err != nil {
				t.Fatalf("DeliverDelayedReply: %v", err)
			}
			after := countFallback(h.sess.OutboundMessages())
			if after.replies != 1 || after.errors != 0 {
				t.Fatalf("after reply: replies=%d errors=%d, want 1/0", after.replies, after.errors)
			}
			if rec := h.sess.replies["reply_1"]; rec == nil || rec.PlaybackState == CardPlaybackSpeechFailed {
				t.Fatalf("reply record = %+v, want not speech_failed", rec)
			}
		})
	}
}

func TestReceiptFallback_NoSpeechWhenCaptureActive(t *testing.T) {
	h := newReceiptFallbackHarness(t, ToolOutcomeAccepted, func(h *receiptFallbackHarness) receiptFn {
		return func(ctx context.Context, _ string, _ ToolResultMessage) (SpokenResponse, error) {
			if err := h.sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
				V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: h.epoch, Presence: PresenceTalking,
			}); err != nil {
				t.Errorf("talking: %v", err)
			}
			return SpokenResponse{}, ErrUnexpectedToolCall
		}
	}, nil)
	_ = h.turn(t, "u1", 1, "req_fb")
	c := countFallback(h.sess.OutboundMessages())
	if c.fallbackCaptions != 1 || c.unavailable != 0 || c.receipts != 0 || c.cues != 0 || c.errors != 0 {
		t.Fatalf("captions/status/receipts/cues/errors = %d/%d/%d/%d/%d, want 1/0/0/0/0 (deliberate silence carries no status)", c.fallbackCaptions, c.unavailable, c.receipts, c.cues, c.errors)
	}
}

func TestReceiptFallback_AwayDuringTurnStillCompletesWithTextOnly(t *testing.T) {
	h := newReceiptFallbackHarness(t, ToolOutcomeAccepted, func(h *receiptFallbackHarness) receiptFn {
		return func(ctx context.Context, _ string, _ ToolResultMessage) (SpokenResponse, error) {
			_ = h.sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
				V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: h.epoch, Presence: PresenceAway,
			})
			return SpokenResponse{}, ErrUnexpectedToolCall
		}
	}, nil)
	// Presence changes never cancel a committed turn: it completes and its
	// outcome is shown as text, with no cue or speech while away.
	err := h.turn(t, "u1", 1, "req_fb")
	var stageErr *ProviderStageError
	if !errors.As(err, &stageErr) || !stageErr.Handled {
		t.Fatalf("turn returned %v, want handled receipt fallback", err)
	}
	c := countFallback(h.sess.OutboundMessages())
	if c.fallbackCaptions != 1 || c.unavailable != 0 || c.receipts != 0 || c.cues != 0 || c.errors != 0 {
		t.Fatalf("captions/status/receipts/cues/errors = %d/%d/%d/%d/%d, want 1/0/0/0/0 (deliberate silence carries no status)", c.fallbackCaptions, c.unavailable, c.receipts, c.cues, c.errors)
	}
}

// An ordinary provider failure after the receipt exists (transport error in
// the receipt response or in synthesis) keeps the canonical committed outcome
// with the status once: a handled stage error that keeps the cause, no generic
// session.error, no retry and no resend.
func TestReceiptFallback_ProviderFailuresKeepCommittedOutcome(t *testing.T) {
	transport := &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset")}
	captions := map[ToolOutcome]string{
		ToolOutcomeAccepted:  ReceiptFallbackCaption,
		ToolOutcomeDenied:    DeniedReceiptFallbackSpokenText,
		ToolOutcomeUnknown:   UnknownReceiptFallbackSpokenText,
		ToolOutcomeAmbiguous: AmbiguousReceiptFallbackSpokenText,
	}
	stages := map[string]ErrorStage{"receipt": ErrorStageReceiptResponse, "synthesis": ErrorStageSpeechSynthesis}
	for outcome, want := range captions {
		for name, stage := range stages {
			t.Run(string(outcome)+"/"+name, func(t *testing.T) {
				var h *receiptFallbackHarness
				if name == "receipt" {
					h = newReceiptFallbackHarness(t, outcome, failReceipt(transport), nil)
				} else {
					h = newReceiptFallbackHarness(t, outcome, spokenOK, transport)
				}
				if outcome == ToolOutcomeAmbiguous {
					h.disp.dispatchFn = func(_ context.Context, req DispatchRequest) (DispatchReceipt, error) {
						return DispatchReceipt{RequestID: req.RequestID, Outcome: ToolOutcomeAmbiguous, Reason: "multiple matches",
							Candidates: []RecipientCandidate{{AgentID: "build-red", Project: "red"}, {AgentID: "build-blue", Project: "blue"}}}, nil
					}
				}
				err := h.turn(t, "u1", 1, "req_fb")
				var stageErr *ProviderStageError
				if !errors.As(err, &stageErr) || !stageErr.Handled || stageErr.Stage != stage || !errors.Is(err, transport) {
					t.Fatalf("err = %v, want handled %s error keeping the cause", err, stage)
				}
				var got []string
				for _, m := range h.sess.OutboundMessages() {
					switch mm := m.(type) {
					case CaptionUpdateMessage:
						got = append(got, mm.Text)
					case SessionErrorMessage:
						t.Fatalf("unexpected session.error %+v", mm)
					}
				}
				if len(got) != 2 || got[0] != want || got[1] != AudioUnavailableText {
					t.Fatalf("captions = %q, want [%q %q]", got, want, AudioUnavailableText)
				}
				if h.disp.calls != 1 || h.receiptCalls != 1 {
					t.Fatalf("dispatch/receipt calls = %d/%d, want 1/1 (no retry)", h.disp.calls, h.receiptCalls)
				}
			})
		}
	}
}

func TestReceiptFallback_ReplyArrivesDuringConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		receipt  func(*receiptFallbackHarness) receiptFn
		synthErr error
	}{
		{"empty", func(*receiptFallbackHarness) receiptFn {
			return func(context.Context, string, ToolResultMessage) (SpokenResponse, error) { return SpokenResponse{}, nil }
		}, nil},
		{"unexpected_tool", failReceipt(ErrUnexpectedToolCall), nil},
		{"speech_unavailable", spokenOK, ErrSpeechUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newReceiptFallbackHarness(t, ToolOutcomeAccepted, func(h *receiptFallbackHarness) receiptFn {
				return func(ctx context.Context, id string, r ToolResultMessage) (SpokenResponse, error) {
					// Deliver synchronously while the receipt is in flight, before the provider returns.
					for _, mid := range []string{"first", "second"} {
						if err := h.sess.DeliverDelayedReply(ctx, IncomingReply{MessageID: mid, Sender: "build-red", Project: "red", Summary: "Done", FrameCount: 1}); err != nil {
							t.Fatal(err)
						}
					}
					if c := countFallback(h.sess.OutboundMessages()); c.replies != 0 {
						t.Fatalf("premature playback: %+v", c)
					}
					return tc.receipt(h)(ctx, id, r)
				}
			}, tc.synthErr)
			var stageErr *ProviderStageError
			if err := h.turn(t, "u1", 1, "req_fb"); !errors.As(err, &stageErr) || !stageErr.Handled {
				t.Fatalf("expected handled fallback: %v", err)
			}
			// One caption with the status and no receipt audio; the first queued
			// reply plays as its own story.
			if c := countFallback(h.sess.OutboundMessages()); c.receipts != 0 || c.fallbackCaptions != 1 || c.unavailable != 1 || c.replies != 1 {
				t.Fatalf("expected one caption, one status and one linked story: %+v", c)
			}
			for _, m := range h.sess.OutboundMessages() {
				if start, ok := m.(PlaybackStartMessage); ok && start.Kind == PlaybackKindReply {
					if len(start.MessageIDs) != 1 || start.MessageIDs[0] != "first" {
						t.Fatalf("wrong first reply: %v", start.MessageIDs)
					}
					if err := h.sess.HandlePlaybackAck(context.Background(), cueAck(h.epoch, start.PlaybackID, start.Generation, PlaybackAckCompleted)); err != nil {
						t.Fatal(err)
					}
				}
			}
			if c := countFallback(h.sess.OutboundMessages()); c.replies != 2 || c.errors != 0 {
				t.Fatalf("queue did not advance: %+v", c)
			}
			if h.disp.calls != 1 {
				t.Fatalf("dispatch count = %d", h.disp.calls)
			}
		})
	}
}

// A suppressed accepted-send confirmation followed by a fast linked agent
// reply (the "rabbit" sequence) yields one fallback confirmation, one linked
// reply story, and no resend or provider retry.
func TestReceiptFallback_RabbitSequence_OneFallbackOneLinkedStoryZeroResend(t *testing.T) {
	suppressed := fmt.Errorf("%w: invariant_suppressed marker", ErrSpeechUnavailable)
	receiptCalls := 0
	h := newReceiptFallbackHarness(t, ToolOutcomeAccepted, func(h *receiptFallbackHarness) receiptFn {
		return func(ctx context.Context, _ string, _ ToolResultMessage) (SpokenResponse, error) {
			receiptCalls++
			// The agent answers before the confirmation finishes.
			if err := h.sess.DeliverDelayedReply(ctx, IncomingReply{
				MessageID: "reply_rabbit", ReplyToMessageID: "msg_synthetic_1",
				Sender: "build-red", Project: "red", Summary: "The rabbit is white.", FrameCount: 3,
			}); err != nil {
				t.Errorf("DeliverDelayedReply: %v", err)
			}
			return SpokenResponse{Text: "Okay, I sent that to build-red.", FrameCount: 2}, nil
		}
	}, suppressed)
	h.sess.SetFeedCorrelation(true)

	err := h.turn(t, "u1", 1, "req_fb")
	var stageErr *ProviderStageError
	if !errors.As(err, &stageErr) || !stageErr.Handled {
		t.Fatalf("err = %v, want handled fallback", err)
	}

	msgs := h.sess.OutboundMessages()
	c := countFallback(msgs)
	if c.unavailable != 1 || c.fallbackCaptions != 1 || c.receipts != 0 || c.errors != 0 {
		t.Fatalf("status/captions/receipts/errors = %d/%d/%d/%d, want 1/1/0/0", c.unavailable, c.fallbackCaptions, c.receipts, c.errors)
	}
	// The linked story plays on its own behind its normal arrival cue.
	if c.replies != 1 || c.errors != 0 {
		t.Fatalf("replies/errors = %d/%d, want 1/0", c.replies, c.errors)
	}
	// The card is re-emitted as its playback state changes; the story is the
	// single distinct linked message.
	cards, accepted := map[string]bool{}, 0
	for _, m := range msgs {
		switch msg := m.(type) {
		case ReplyCardMessage:
			if msg.ReplyToMessageID != "msg_synthetic_1" {
				t.Errorf("card %q reply_to = %q, want the accepted send", msg.MessageID, msg.ReplyToMessageID)
			}
			cards[msg.MessageID] = true
		case ToolResultMessage:
			if msg.Outcome == ToolOutcomeAccepted {
				accepted++
			}
		}
	}
	if len(cards) != 1 || !cards["reply_rabbit"] || accepted != 1 {
		t.Fatalf("linked stories=%v accepted receipts=%d, want one story and one receipt", cards, accepted)
	}
	if h.disp.calls != 1 || receiptCalls != 1 {
		t.Fatalf("dispatch calls=%d receipt calls=%d, want 1/1 (no resend)", h.disp.calls, receiptCalls)
	}
}

// An accepted send never triggers a second provider receipt request or a
// second dispatch when the confirmation is suppressed or synthesis fails.
func TestReceiptFallback_AcceptedSendNeverRetriesProvider(t *testing.T) {
	suppressed := fmt.Errorf("%w: invariant_suppressed marker", ErrSpeechUnavailable)
	for name, synthErr := range map[string]error{"suppressed": suppressed, "synthesis_unavailable": ErrSpeechUnavailable} {
		t.Run(name, func(t *testing.T) {
			receiptCalls, synthCalls := 0, 0
			h := newReceiptFallbackHarness(t, ToolOutcomeAccepted, func(*receiptFallbackHarness) receiptFn {
				return func(context.Context, string, ToolResultMessage) (SpokenResponse, error) {
					receiptCalls++
					return SpokenResponse{Text: "Sent it.", FrameCount: 2}, nil
				}
			}, synthErr)
			orig := h.sess.provider
			h.sess.provider = countingSynth{Provider: orig, n: &synthCalls}
			_ = h.turn(t, "u1", 1, "req_fb")
			if receiptCalls != 1 || h.disp.calls != 1 {
				t.Fatalf("receipt calls=%d dispatch calls=%d, want 1/1", receiptCalls, h.disp.calls)
			}
			if synthCalls != 1 { // the failed confirmation attempt only; no substitute speech
				t.Fatalf("synth calls = %d, want 1 (failed confirmation only)", synthCalls)
			}
		})
	}
}

type countingSynth struct {
	Provider
	n *int
}

func (c countingSynth) SynthesizeSpeech(ctx context.Context, refID, text string, f AudioFormat, fc int) ([][]byte, error) {
	*c.n++
	return c.Provider.SynthesizeSpeech(ctx, refID, text, f, fc)
}

func cueAck(epoch uint64, id string, gen uint64, status PlaybackAckStatus) PlaybackAckMessage {
	return PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch, PlaybackID: id,
		Generation: gen, Seq: 0, Status: status, CreditGrant: 1,
	}
}

// A refused playback gate (for example a lost playback lease) on an otherwise
// eligible receipt shows the receipt as text with the status once, with no
// session.error, no audio and no resend.
func TestReceiptFallback_PlaybackGateDeniedShowsReceiptWithStatusOnce(t *testing.T) {
	h := newReceiptFallbackHarness(t, ToolOutcomeAccepted, spokenOK, nil)
	h.sess.SetPlaybackGate(func(context.Context) bool { return false })
	if err := h.turn(t, "u1", 1, "req_fb"); err != nil {
		t.Fatalf("turn: %v", err)
	}
	var captions []string
	for _, m := range h.sess.OutboundMessages() {
		switch mm := m.(type) {
		case CaptionUpdateMessage:
			captions = append(captions, mm.Text)
		case PlaybackStartMessage:
			t.Fatalf("unexpected playback %+v", mm)
		case SessionErrorMessage:
			t.Fatalf("unexpected session.error %+v", mm)
		}
	}
	if len(captions) != 2 || captions[0] != "Sent to build-red in project red." || captions[1] != AudioUnavailableText {
		t.Fatalf("captions = %q, want the receipt then the status once", captions)
	}
	if n := len(h.sess.OutboundFrames()); n != 0 {
		t.Fatalf("emitted %d audio frames", n)
	}
	if h.disp.calls != 1 || h.receiptCalls != 1 {
		t.Fatalf("dispatch/receipt calls = %d/%d, want 1/1", h.disp.calls, h.receiptCalls)
	}
}
