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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"testing"
)

func cuePCMSamples(frames [][]byte) []int16 {
	var out []int16
	for _, f := range frames {
		for i := 0; i+1 < len(f); i += 2 {
			out = append(out, int16(uint16(f[i])|uint16(f[i+1])<<8))
		}
	}
	return out
}

func rmsOf(x []int16) float64 {
	var sum float64
	for _, v := range x {
		sum += float64(v) * float64(v)
	}
	return math.Sqrt(sum / float64(len(x)))
}

func TestSpeechUnavailableCueAsset(t *testing.T) {
	format := DefaultAudioFormat()
	frames := speechUnavailableCueFrames(format)

	// 32,640 samples at 24 kHz = 1.36 s = 68 x 20 ms frames.
	if len(frames) != 68 {
		t.Fatalf("frames = %d, want 68", len(frames))
	}
	for i, f := range frames {
		if len(f) != 960 {
			t.Fatalf("frame %d is %d bytes, want 960 (PCM16 mono 20 ms @ 24 kHz)", i, len(f))
		}
	}
	x := cuePCMSamples(frames)
	if len(x) != 32640 {
		t.Fatalf("samples = %d, want 32640", len(x))
	}
	// Reference WAV produced by the generator script; independent oracle.
	sum := sha256.Sum256(speechUnavailableCuePCM)
	if got, want := hex.EncodeToString(sum[:]), "e0f8a8f4cdc08526eae322bdb77817a72853346285843363a905a429dbeb3fe9"; got != want {
		t.Fatalf("asset sha256 = %s, want %s", got, want)
	}

	// Soft: peak 10000/32768 (about -10 dBFS), starts and ends at exactly zero.
	var peak int
	for _, v := range x {
		peak = max(peak, int(math.Abs(float64(v))))
	}
	if peak != 10000 {
		t.Fatalf("peak = %d, want 10000", peak)
	}
	if x[0] != 0 || x[len(x)-1] != 0 {
		t.Fatalf("edges = %d,%d, want 0,0", x[0], x[len(x)-1])
	}

	// Envelope: quiet attack, loud body, then a full decay to near silence.
	const sr = 24000
	attack := rmsOf(x[:sr/200])       // first 5 ms
	body := rmsOf(x[sr/20 : sr*3/10]) // 50..300 ms
	tail := rmsOf(x[len(x)-sr*3/20:]) // last 150 ms
	late := rmsOf(x[sr*9/10 : sr])    // 900..1000 ms
	if !(attack < body/3) {
		t.Fatalf("attack rms %.0f not soft relative to body %.0f", attack, body)
	}
	if !(late < body/2 && tail < late) {
		t.Fatalf("no monotone decay: body=%.0f late=%.0f tail=%.0f", body, late, tail)
	}
	if tail > 50 {
		t.Fatalf("tail rms %.0f not faded out", tail)
	}
	// The decay tail must survive framing: the last frames are not dropped.
	if rmsOf(cuePCMSamples(frames[60:])) == 0 {
		t.Fatal("tail frames are silent; tail was truncated")
	}
}

func TestSpeechUnavailableCueFramesDeterministicAndResampled(t *testing.T) {
	a := speechUnavailableCueFrames(DefaultAudioFormat())
	b := speechUnavailableCueFrames(DefaultAudioFormat())
	for i := range a {
		if string(a[i]) != string(b[i]) {
			t.Fatalf("frame %d not deterministic", i)
		}
	}
	f16 := AudioFormat{Encoding: AudioEncodingPCM16, SampleRateHz: 16000, Channels: 1, FrameDurationMs: 20}
	got := speechUnavailableCueFrames(f16)
	if len(got) != 68 {
		t.Fatalf("16 kHz frames = %d, want 68", len(got))
	}
	for i, f := range got {
		if len(f) != f16.BytesPerFrame() {
			t.Fatalf("16 kHz frame %d is %d bytes, want %d", i, len(f), f16.BytesPerFrame())
		}
	}
	if got := speechUnavailableCueFrames(AudioFormat{Encoding: "opus", SampleRateHz: 24000, Channels: 1, FrameDurationMs: 20}); got != nil {
		t.Fatalf("non-PCM16 format must yield no cue, got %d frames", len(got))
	}
}

type cueStream struct {
	start  PlaybackStartMessage
	frames []AudioFrame
	end    *PlaybackEndMessage
	cancel *PlaybackEndMessage
}

// cueStreams groups outbound cue playback streams by playback id, in order.
func cueStreams(sess *Session) []*cueStream {
	var out []*cueStream
	byID := map[string]*cueStream{}
	byGen := map[uint64]*cueStream{}
	for _, m := range sess.OutboundMessages() {
		switch v := m.(type) {
		case PlaybackStartMessage:
			if v.Kind == PlaybackKindCue {
				cs := &cueStream{start: v}
				byID[v.PlaybackID] = cs
				byGen[v.Generation] = cs
				out = append(out, cs)
			}
		case PlaybackEndMessage:
			if cs := byID[v.PlaybackID]; cs != nil {
				v := v
				if v.Reason == PlaybackEndCancelled {
					cs.cancel = &v
				} else {
					cs.end = &v
				}
			}
		}
	}
	for _, f := range sess.OutboundFrames() {
		if cs := byGen[f.Generation]; cs != nil {
			cs.frames = append(cs.frames, f)
		}
	}
	return out
}

func failDelayedSpeech(t *testing.T, sess *Session, prov *SimProvider, id string) {
	t.Helper()
	prov.FailSpeechFor(id, errors.New("simulated tts outage"))
	if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: id, Sender: "build-red", Project: "red", Summary: "Canary rollback finished cleanly.",
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
}

func TestSpeechUnavailableCueFullDeliveryAndAcks(t *testing.T) {
	sess, prov, _, epoch := newConnectedSimSession(t, newFakeClock())
	failDelayedSpeech(t, sess, prov, "msg_fail_1")

	cues := cueStreams(sess)
	if len(cues) != 1 {
		t.Fatalf("cue streams = %d, want 1", len(cues))
	}
	cs := cues[0]
	if cs.start.TotalFrames != 68 || len(cs.frames) != 68 {
		t.Fatalf("total=%d frames=%d, want 68/68", cs.start.TotalFrames, len(cs.frames))
	}
	for i, f := range cs.frames {
		if f.Sequence != uint64(i) || f.Flags&FrameFlagCue == 0 {
			t.Fatalf("frame %d: seq=%d flags=%#x", i, f.Sequence, f.Flags)
		}
		if wantEOS := i == 67; (f.Flags&FrameFlagEndOfStream != 0) != wantEOS {
			t.Fatalf("frame %d end-of-stream flag wrong (flags=%#x)", i, f.Flags)
		}
	}
	if cs.end == nil || cs.end.Reason != PlaybackEndGenerated || cs.end.LastSentSeq != 67 || cs.cancel != nil {
		t.Fatalf("end=%+v cancel=%+v, want generated last_sent_seq 67", cs.end, cs.cancel)
	}
	// Ordering on the wire: start, frames 0..67, end.
	var order []string
	for _, it := range sess.DrainOutboundOrdered() {
		switch {
		case it.Message != nil:
			if _, ok := it.Message.(PlaybackStartMessage); ok {
				order = append(order, "start")
			}
			if _, ok := it.Message.(PlaybackEndMessage); ok {
				order = append(order, "end")
			}
		default:
			order = append(order, "frame")
		}
	}
	if len(order) != 70 || order[0] != "start" || order[69] != "end" {
		t.Fatalf("wire order = %d items, first=%s last=%s", len(order), order[0], order[len(order)-1])
	}

	errsBefore := countSessionErrors(sess)
	ack := func(seq int64, st PlaybackAckStatus) error {
		return sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
			PlaybackID: cs.start.PlaybackID, Generation: cs.start.Generation, Seq: seq, Status: st,
		})
	}
	for _, seq := range []int64{0, 1, 33, 66} {
		if err := ack(seq, PlaybackAckProgress); err != nil {
			t.Fatalf("progress ack %d: %v", seq, err)
		}
	}
	if err := ack(67, PlaybackAckCompleted); err != nil {
		t.Fatalf("completed ack: %v", err)
	}
	if err := ack(68, PlaybackAckProgress); err == nil {
		t.Fatal("ack beyond the cue's last frame must be rejected")
	}
	if err := ack(67, PlaybackAckCompleted); err == nil {
		t.Fatal("duplicate completed ack must be rejected as stale")
	}
	if got := countSessionErrors(sess) - errsBefore; got != 2 {
		t.Fatalf("session errors from acks = %d, want exactly the 2 rejected acks", got)
	}
}

func countSessionErrors(sess *Session) int {
	n := 0
	for _, m := range sess.OutboundMessages() {
		if _, ok := m.(SessionErrorMessage); ok {
			n++
		}
	}
	return n
}

func TestSpeechUnavailableCueOnlyOnDelayedSpeechFailure(t *testing.T) {
	// Successful reply: the cue stays the single-frame arrival cue.
	sess, _, _, _ := newConnectedSimSession(t, newFakeClock())
	if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "msg_ok", Sender: "build-red", Project: "red", Summary: "Build green.", FrameCount: 8,
	}); err != nil {
		t.Fatal(err)
	}
	cues := cueStreams(sess)
	if len(cues) != 1 || cues[0].start.TotalFrames != 1 || len(cues[0].frames) != 1 || cues[0].end.LastSentSeq != 0 {
		t.Fatalf("successful reply cue changed: %+v", cues)
	}

	// Accepted-receipt fallback keeps its embedded speech and emits no cue.
	frames := receiptFallbackFrames(DefaultAudioFormat())
	if want := (59570/2 + 479) / 480; len(frames) != want {
		t.Fatalf("receipt fallback frames = %d, want %d", len(frames), want)
	}
}

func TestSpeechUnavailableCueInterruptionAndNoStacking(t *testing.T) {
	cancelsFor := func(sess *Session) (n int) {
		for _, cs := range cueStreams(sess) {
			if cs.cancel != nil {
				n++
			}
		}
		return
	}

	t.Run("user_input_cancels_cue_once", func(t *testing.T) {
		sess, prov, _, epoch := newConnectedSimSession(t, newFakeClock())
		failDelayedSpeech(t, sess, prov, "msg_fail_1")
		start := InputStartMessage{V: ProtocolVersion, Type: TypeInputStart, Epoch: epoch,
			UtteranceID: "u1", StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat()}
		if err := sess.HandleInputStart(start, "r1", "hello"); err != nil {
			t.Fatal(err)
		}
		cs := cueStreams(sess)[0]
		if cs.cancel == nil || cs.cancel.PlaybackID != cs.start.PlaybackID || cs.cancel.Generation != cs.start.Generation {
			t.Fatalf("cue not cancelled on barge-in: %+v", cs.cancel)
		}
		// The client's late interrupted ack is consumed quietly; no second cancel.
		errs := countSessionErrors(sess)
		if err := sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
			PlaybackID: cs.start.PlaybackID, Generation: cs.start.Generation, Seq: 12, Status: PlaybackAckInterrupted,
		}); err != nil || countSessionErrors(sess) != errs {
			t.Fatalf("late interrupted ack: err=%v", err)
		}
		if cancelsFor(sess) != 1 {
			t.Fatalf("cancelled cues = %d, want 1", cancelsFor(sess))
		}
	})

	t.Run("session_cancel_stops_cue", func(t *testing.T) {
		sess, prov, _, epoch := newConnectedSimSession(t, newFakeClock())
		failDelayedSpeech(t, sess, prov, "msg_fail_1")
		cs := cueStreams(sess)[0]
		if err := sess.HandleSessionCancel(SessionCancelMessage{
			V: ProtocolVersion, Type: TypeSessionCancel, Epoch: epoch,
			Generation: cs.start.Generation, PlaybackID: cs.start.PlaybackID, Reason: "stop",
		}); err != nil {
			t.Fatal(err)
		}
		if cancelsFor(sess) != 1 {
			t.Fatalf("cancelled cues = %d, want 1", cancelsFor(sess))
		}
	})

	t.Run("repeated_fallback_replaces_cue", func(t *testing.T) {
		sess, prov, _, _ := newConnectedSimSession(t, newFakeClock())
		failDelayedSpeech(t, sess, prov, "msg_fail_1")
		failDelayedSpeech(t, sess, prov, "msg_fail_2")
		cues := cueStreams(sess)
		if len(cues) != 2 {
			t.Fatalf("cue streams = %d, want 2", len(cues))
		}
		if cues[0].cancel == nil || cues[1].cancel != nil {
			t.Fatalf("older cue must be cancelled and newest left playing: %+v / %+v", cues[0].cancel, cues[1].cancel)
		}
		if len(cues[1].frames) != 68 {
			t.Fatalf("replacement cue frames = %d, want 68", len(cues[1].frames))
		}
	})

	t.Run("new_reply_cancels_cue_before_playback_start", func(t *testing.T) {
		sess, prov, _, _ := newConnectedSimSession(t, newFakeClock())
		failDelayedSpeech(t, sess, prov, "msg_fail_1")
		if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
			MessageID: "msg_ok", Sender: "build-red", Project: "red", Summary: "Build green.", FrameCount: 8,
		}); err != nil {
			t.Fatal(err)
		}
		cs := cueStreams(sess)[0]
		if cs.cancel == nil {
			t.Fatal("fallback cue must be cancelled when a new reply starts")
		}
		cancelIdx, replyIdx := -1, -1
		for i, m := range sess.OutboundMessages() {
			switch v := m.(type) {
			case PlaybackEndMessage:
				if v.Reason == PlaybackEndCancelled && v.PlaybackID == cs.start.PlaybackID {
					cancelIdx = i
				}
			case PlaybackStartMessage:
				if v.Kind == PlaybackKindReply {
					replyIdx = i
				}
			}
		}
		if cancelIdx < 0 || replyIdx < 0 || cancelIdx > replyIdx {
			t.Fatalf("cancel idx %d must precede reply start idx %d", cancelIdx, replyIdx)
		}
	})
	// A newer single-frame cue (arrival cue or return catch-up cue) must cancel
	// the bottle before its own playback.start, or the client ignores the cancel.
	assertCancelPrecedesLaterStarts := func(t *testing.T, sess *Session) {
		t.Helper()
		bottle := cueStreams(sess)[0]
		cancelIdx := -1
		for i, m := range sess.OutboundMessages() {
			switch v := m.(type) {
			case PlaybackEndMessage:
				if v.Reason == PlaybackEndCancelled && v.PlaybackID == bottle.start.PlaybackID {
					cancelIdx = i
				}
			case PlaybackStartMessage:
				if v.PlaybackID != bottle.start.PlaybackID && cancelIdx < 0 {
					t.Fatalf("playback.start %s (gen %d) precedes the bottle's cancel", v.PlaybackID, v.Generation)
				}
			}
		}
		if cancelIdx < 0 {
			t.Fatal("bottle was never cancelled")
		}
	}

	t.Run("newer_arrival_cue_cancels_cue_first", func(t *testing.T) {
		sess, prov, _, _ := newConnectedSimSession(t, newFakeClock())
		failDelayedSpeech(t, sess, prov, "msg_fail_1")
		if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
			MessageID: "msg_ok", Sender: "build-red", Project: "red", Summary: "Build green.", FrameCount: 8,
		}); err != nil {
			t.Fatal(err)
		}
		assertCancelPrecedesLaterStarts(t, sess)
	})

	t.Run("newer_return_catchup_cue_cancels_cue_first", func(t *testing.T) {
		sess, prov, _, _ := newConnectedSimSession(t, newFakeClock())
		failDelayedSpeech(t, sess, prov, "msg_fail_1")
		sess.mu.Lock()
		err := sess.emitCueLocked(context.Background(), "return_catchup_cue")
		sess.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		assertCancelPrecedesLaterStarts(t, sess)
	})
}
