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
	"math"
	"testing"
)

func suppressedHarness(t *testing.T) *receiptFallbackHarness {
	t.Helper()
	return newReceiptFallbackHarness(t, ToolOutcomeAccepted, spokenOK, fmt.Errorf("%w: invariant_suppressed", ErrSpeechUnavailable))
}

// receiptFramesPCM collects the binary payloads of the last receipt stream.
func receiptFramesPCM(t *testing.T, h *receiptFallbackHarness) [][]byte {
	t.Helper()
	start := lastReceiptStart(t, h.sess.OutboundMessages())
	var out [][]byte
	for _, f := range h.sess.OutboundFrames() {
		if f.StreamID == start.StreamID {
			out = append(out, f.Payload)
		}
	}
	return out
}

func TestReceiptFallbackAsset_IsIntelligibleNonTonePCM16(t *testing.T) {
	format := DefaultAudioFormat()
	frames := receiptFallbackFrames(format)
	if len(frames) == 0 {
		t.Fatal("no fallback frames")
	}
	ms := len(frames) * format.FrameDurationMs
	if ms < 700 || ms > 3000 {
		t.Fatalf("duration %d ms outside speech-like range", ms)
	}
	var energy float64
	var n, crossings int
	var prev int16
	var peak int16
	for _, f := range frames {
		if len(f) != format.BytesPerFrame() {
			t.Fatalf("frame len %d, want %d", len(f), format.BytesPerFrame())
		}
		for i := 0; i+1 < len(f); i += 2 {
			v := int16(uint16(f[i]) | uint16(f[i+1])<<8)
			energy += float64(v) * float64(v)
			if (v >= 0) != (prev >= 0) {
				crossings++
			}
			if v > peak {
				peak = v
			}
			prev = v
			n++
		}
	}
	if rms := math.Sqrt(energy / float64(n)); rms < 500 {
		t.Fatalf("rms %.0f: asset is near-silent", rms)
	}
	if peak < 3000 {
		t.Fatalf("peak %d too low", peak)
	}
	// A pure tone/blip would have a tiny, constant zero-crossing rate; speech
	// spans many distinct frame-level energies.
	distinct := map[int]bool{}
	for _, f := range frames {
		var e float64
		for i := 0; i+1 < len(f); i += 2 {
			v := float64(int16(uint16(f[i]) | uint16(f[i+1])<<8))
			e += v * v
		}
		distinct[int(math.Log2(e/float64(len(f)/2)+1))] = true
	}
	if len(distinct) < 5 {
		t.Fatalf("only %d distinct energy levels; asset looks like a tone", len(distinct))
	}
	if crossings < 500 {
		t.Fatalf("zero crossings %d too few", crossings)
	}
}

func TestReceiptFallbackAsset_ResamplesToOtherFormats(t *testing.T) {
	for _, rate := range []int{16000, 48000} {
		f := AudioFormat{Encoding: AudioEncodingPCM16, SampleRateHz: rate, Channels: 1, FrameDurationMs: 20}
		frames := receiptFallbackFrames(f)
		base := receiptFallbackFrames(DefaultAudioFormat())
		if d := len(frames) - len(base); d < -1 || d > 1 {
			t.Fatalf("rate %d: %d frames vs %d at 24k", rate, len(frames), len(base))
		}
		for _, fr := range frames {
			if len(fr) != f.BytesPerFrame() {
				t.Fatalf("rate %d: frame len %d", rate, len(fr))
			}
		}
	}
	if receiptFallbackFrames(AudioFormat{Encoding: AudioEncodingPCM16, SampleRateHz: 24000, Channels: 2, FrameDurationMs: 20}) != nil {
		t.Fatal("stereo must not be supported")
	}
}

func TestReceiptFallback_AcceptedSuppressedPlaysSpokenAsset(t *testing.T) {
	h := suppressedHarness(t)
	_ = h.turn(t, "u1", 1, "req_fb")
	msgs := h.sess.OutboundMessages()

	c := countFallback(msgs)
	if c.receipts != 1 || c.cues != 0 || c.spokenCaptions != 1 || c.fallbackCaptions != 0 || c.errors != 0 {
		t.Fatalf("counts = %+v, want 1 receipt, 0 cues, 1 spoken caption", c)
	}
	start := lastReceiptStart(t, msgs)
	want := receiptFallbackFrames(DefaultAudioFormat())
	if start.TotalFrames != len(want) || start.TotalFrames*DefaultFrameDurationMs < 700 {
		t.Fatalf("total_frames = %d, want %d (>=700ms)", start.TotalFrames, len(want))
	}
	// Caption is bound to the receipt playback and matches the spoken words exactly.
	var captioned bool
	for _, m := range msgs {
		if cm, ok := m.(CaptionUpdateMessage); ok && cm.Text == "Okay, I sent it" {
			captioned = cm.PlaybackID == start.PlaybackID
		}
	}
	if !captioned {
		t.Fatal("caption not bound to fallback playback")
	}
	// Frames are the real asset, not silence.
	got := receiptFramesPCM(t, h)
	if len(got) == 0 {
		t.Fatal("no audio frames emitted")
	}
	var nonzero bool
	for _, b := range got[0] {
		if b != 0 {
			nonzero = true
		}
	}
	if string(got[0]) != string(want[0]) {
		t.Fatalf("first frame differs from asset (nonzero=%v)", nonzero)
	}
	// Exactly one dispatch, one plan, one receipt call; the only synth call is
	// none at all (the fallback is local).
	if h.disp.calls != 1 || h.planCalls != 1 || h.receiptCalls != 1 {
		t.Fatalf("dispatch/plan/receipt calls = %d/%d/%d, want 1/1/1", h.disp.calls, h.planCalls, h.receiptCalls)
	}
	if h.synthCalls != 1 {
		t.Fatalf("synth calls = %d, want 1 (the suppressed provider attempt only)", h.synthCalls)
	}
}

func TestReceiptFallback_RabbitSequenceOneSpokenThenOneStory(t *testing.T) {
	h := suppressedHarness(t)
	_ = h.turn(t, "u1", 1, "req_fb")
	// Fast linked reply arrives while the fallback is still playing.
	if err := h.sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "reply_1", Sender: "build-red", Project: "red", Summary: "Done.", FrameCount: 4,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
	if c := countFallback(h.sess.OutboundMessages()); c.replies != 0 {
		t.Fatalf("reply started over the fallback: %+v", c)
	}
	synthBefore := h.synthCalls
	completeLastReceipt(t, h)
	c := countFallback(h.sess.OutboundMessages())
	if c.spokenCaptions != 1 || c.receipts != 1 || c.replies != 1 || c.cues != 0 || c.errors != 0 {
		t.Fatalf("counts = %+v, want 1 spoken, 1 story, 0 cues", c)
	}
	if h.disp.calls != 1 || h.planCalls != 1 || h.receiptCalls != 1 {
		t.Fatalf("dispatch/plan/receipt = %d/%d/%d, want 1/1/1 (no resend)", h.disp.calls, h.planCalls, h.receiptCalls)
	}
	if h.synthCalls != synthBefore+1 {
		t.Fatalf("synth calls after fallback = %d, want exactly the story's one", h.synthCalls-synthBefore)
	}
}

func TestReceiptFallback_InterruptStopsSpokenFallbackAndKeepsQueue(t *testing.T) {
	h := suppressedHarness(t)
	_ = h.turn(t, "u1", 1, "req_fb")
	start := lastReceiptStart(t, h.sess.OutboundMessages())
	if err := h.sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "reply_1", Sender: "build-red", Project: "red", Summary: "Done.", FrameCount: 4,
	}); err != nil {
		t.Fatal(err)
	}
	ack := cueAck(h.epoch, start.PlaybackID, start.Generation, PlaybackAckInterrupted)
	if err := h.sess.HandlePlaybackAck(context.Background(), ack); err != nil {
		t.Fatalf("interrupted ack: %v", err)
	}
	h.sess.mu.Lock()
	active := h.sess.activePlayback
	rec := h.sess.replies["reply_1"]
	h.sess.mu.Unlock()
	if active != nil && active.Kind == PlaybackKindReceipt {
		t.Fatal("fallback still active after interruption")
	}
	if rec == nil || rec.Completed || rec.Dismissed {
		t.Fatalf("queued reply stranded or consumed: %+v", rec)
	}
	if c := countFallback(h.sess.OutboundMessages()); c.errors != 0 || c.spokenCaptions != 1 || c.receipts != 1 {
		t.Fatalf("counts = %+v", c)
	}
	if h.disp.calls != 1 {
		t.Fatalf("dispatch calls = %d", h.disp.calls)
	}
}

func TestReceiptFallback_BargeInStopsSpokenFallback(t *testing.T) {
	h := suppressedHarness(t)
	_ = h.turn(t, "u1", 1, "req_fb")
	// A new input stream is the barge-in path.
	if err := h.sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: h.epoch, UtteranceID: "u2",
		StreamID: 2, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_2", ""); err != nil {
		t.Fatalf("input.start: %v", err)
	}
	h.sess.mu.Lock()
	active := h.sess.activePlayback
	h.sess.mu.Unlock()
	if active != nil {
		t.Fatalf("playback still active after barge-in: %+v", active.PlaybackID)
	}
}

func TestReceiptFallback_NonAcceptedNeverSaysOkayISentIt(t *testing.T) {
	transport := errors.New("provider down")
	for _, outcome := range []ToolOutcome{ToolOutcomeDenied, ToolOutcomeUnknown, ToolOutcomeAmbiguous} {
		for name, mk := range map[string]func(*receiptFallbackHarness) receiptFn{
			"unexpected_tool": failReceipt(ErrUnexpectedToolCall),
			"empty": func(*receiptFallbackHarness) receiptFn {
				return func(context.Context, string, ToolResultMessage) (SpokenResponse, error) { return SpokenResponse{}, nil }
			},
			"speech_unavailable": spokenOK,
			"transport":          failReceipt(transport),
		} {
			t.Run(string(outcome)+"/"+name, func(t *testing.T) {
				var synthErr error
				if name == "speech_unavailable" {
					synthErr = ErrSpeechUnavailable
				}
				h := newReceiptFallbackHarness(t, outcome, mk, synthErr)
				_ = h.turn(t, "u1", 1, "req_fb")
				for _, m := range h.sess.OutboundMessages() {
					if cm, ok := m.(CaptionUpdateMessage); ok && cm.Text == ReceiptFallbackSpokenText {
						t.Fatalf("%s/%s played %q", outcome, name, cm.Text)
					}
				}
				for _, f := range h.sess.OutboundFrames() {
					if f.Flags&FrameFlagCue == 0 && f.Kind == FrameKindPlayback && len(receiptFallbackFrames(DefaultAudioFormat())) > 0 &&
						string(f.Payload) == string(receiptFallbackFrames(DefaultAudioFormat())[0]) {
						t.Fatalf("%s/%s emitted fallback asset audio", outcome, name)
					}
				}
			})
		}
	}
}
