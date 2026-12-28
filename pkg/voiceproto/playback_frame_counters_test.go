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
	"encoding/binary"
	"errors"
	"reflect"
	"testing"
	"time"
)

// syntheticRampPCM16Frame builds a deterministic mono PCM16 wire frame
// (default 24 kHz, 20 ms = 480 samples = 960 bytes) with a non-zero int16 ramp.
func syntheticRampPCM16Frame(samples int, startVal int16) []byte {
	buf := make([]byte, samples*2)
	for i := 0; i < samples; i++ {
		binary.LittleEndian.PutUint16(buf[i*2:i*2+2], uint16(startVal+int16(i)))
	}
	return buf
}

// syntheticPartialTailPCM16Frame builds a full wire frame where the first
// activeSamples are non-zero and the remaining samples are zero-padded.
func syntheticPartialTailPCM16Frame(totalSamples, activeSamples int, startVal int16) []byte {
	buf := make([]byte, totalSamples*2)
	for i := 0; i < activeSamples && i < totalSamples; i++ {
		binary.LittleEndian.PutUint16(buf[i*2:i*2+2], uint16(startVal+int16(i)))
	}
	return buf
}

// syntheticSilentPCM16Frame builds an all-zero mono PCM16 wire frame.
func syntheticSilentPCM16Frame(samples int) []byte {
	return make([]byte, samples*2)
}

func newCounterTestSession(t *testing.T, creditWindow int) (*Session, SessionReadyMessage) {
	t.Helper()
	ctx := context.Background()
	clk := newFakeClock()
	sess := NewSession(NewSimProvider(), NewSimDispatcher(defaultTestAgents()), SessionConfig{
		SessionID:          "vs_counters_01",
		CreditWindowFrames: creditWindow,
		IdleTimeout:        30 * time.Second,
		Clock:              clk.Now,
	})
	ready, err := sess.HandleHello(ctx, SessionHelloMessage{
		V:                     ProtocolVersion,
		Type:                  TypeSessionHello,
		ClientKind:            ClientKindWeb,
		Audio:                 DefaultAudioFormat(),
		RequestedCreditWindow: creditWindow,
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	return sess, ready
}

func startTestPlayback(t *testing.T, sess *Session, kind PlaybackKind, frames [][]byte) (string, uint64) {
	t.Helper()
	sess.mu.Lock()
	err := sess.beginPlaybackWithFramesLocked(kind, nil, "synthetic test", frames, captionCorrelation{})
	var pbID string
	var gen uint64
	if err == nil && sess.activePlayback != nil {
		pbID = sess.activePlayback.PlaybackID
		gen = sess.activePlayback.Generation
	}
	sess.mu.Unlock()
	if err != nil {
		t.Fatalf("beginPlaybackWithFramesLocked: %v", err)
	}
	return pbID, gen
}

func TestPlaybackFrameCounters_ContentFreeSnapshot(t *testing.T) {
	typ := reflect.TypeOf(PlaybackFrameCounters{})
	if typ.NumField() != 2 {
		t.Fatalf("PlaybackFrameCounters field count = %d, want 2 (content-free uint64 counts only)", typ.NumField())
	}
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if f.Type.Kind() != reflect.Uint64 {
			t.Fatalf("field %s has kind %s, want uint64", f.Name, f.Type.Kind())
		}
	}
}

func TestPlaybackFrameCounters_NonzeroAttempt(t *testing.T) {
	ctx := context.Background()
	const samplesPerFrame = 480 // 24 kHz, 20 ms -> 960 bytes/frame

	t.Run("full_nonzero_ramp_and_retained_after_completion", func(t *testing.T) {
		sess, ready := newCounterTestSession(t, DefaultCreditWindowFrames)
		frames := [][]byte{
			syntheticRampPCM16Frame(samplesPerFrame, 1000),
			syntheticRampPCM16Frame(samplesPerFrame, 1100),
			syntheticRampPCM16Frame(samplesPerFrame, 1200),
			syntheticRampPCM16Frame(samplesPerFrame, 1300),
		}
		pbID, gen := startTestPlayback(t, sess, PlaybackKindReceipt, frames)

		want := PlaybackFrameCounters{EmittedPCMFrames: 4, EmittedNonzeroPCMFrames: 4}
		if got := sess.PlaybackFrameCounters(); got != want {
			t.Fatalf("counters while active = %+v, want %+v", got, want)
		}

		// Complete playback via playback.ack; totals must remain readable.
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V:          ProtocolVersion,
			Type:       TypePlaybackAck,
			Epoch:      ready.Epoch,
			PlaybackID: pbID,
			Generation: gen,
			Seq:        3,
			Status:     PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("HandlePlaybackAck(completed): %v", err)
		}
		if got := sess.PlaybackFrameCounters(); got != want {
			t.Fatalf("counters after completion = %+v, want %+v", got, want)
		}
	})

	t.Run("partial_tail_padded_counts_as_wire_frame", func(t *testing.T) {
		sess, _ := newCounterTestSession(t, DefaultCreditWindowFrames)
		frames := [][]byte{
			syntheticRampPCM16Frame(samplesPerFrame, 500),
			syntheticPartialTailPCM16Frame(samplesPerFrame, 100, 1),
		}
		startTestPlayback(t, sess, PlaybackKindReceipt, frames)

		want := PlaybackFrameCounters{EmittedPCMFrames: 2, EmittedNonzeroPCMFrames: 2}
		if got := sess.PlaybackFrameCounters(); got != want {
			t.Fatalf("counters for partial-tail padded = %+v, want %+v", got, want)
		}
	})
}

func TestPlaybackFrameCounters_SilentZeroAttempt(t *testing.T) {
	const samplesPerFrame = 480
	sess, _ := newCounterTestSession(t, DefaultCreditWindowFrames)
	frames := [][]byte{
		syntheticSilentPCM16Frame(samplesPerFrame),
		syntheticSilentPCM16Frame(samplesPerFrame),
		syntheticSilentPCM16Frame(samplesPerFrame),
		syntheticSilentPCM16Frame(samplesPerFrame),
	}
	startTestPlayback(t, sess, PlaybackKindReceipt, frames)

	want := PlaybackFrameCounters{EmittedPCMFrames: 4, EmittedNonzeroPCMFrames: 0}
	if got := sess.PlaybackFrameCounters(); got != want {
		t.Fatalf("silent counters = %+v, want %+v", got, want)
	}

	// An odd 3-byte frame with one complete zero sample and one trailing odd byte
	// counts as a queued frame (len >= 2) with zero complete non-zero samples.
	startTestPlayback(t, sess, PlaybackKindReceipt, [][]byte{{0x00, 0x00, 0x7f}})
	wantOdd := PlaybackFrameCounters{EmittedPCMFrames: 1, EmittedNonzeroPCMFrames: 0}
	if got := sess.PlaybackFrameCounters(); got != wantOdd {
		t.Fatalf("odd-length zero-sample counters = %+v, want %+v", got, wantOdd)
	}
}

func TestPlaybackFrameCounters_EmptyAndOneByteExcluded_AckUnchanged(t *testing.T) {
	ctx := context.Background()
	const samplesPerFrame = 480

	t.Run("only_empty_and_one_byte_excluded_while_ack_completes", func(t *testing.T) {
		sess, ready := newCounterTestSession(t, DefaultCreditWindowFrames)
		frames := [][]byte{
			{},
			{0x42},
		}
		pbID, gen := startTestPlayback(t, sess, PlaybackKindReceipt, frames)

		want := PlaybackFrameCounters{EmittedPCMFrames: 0, EmittedNonzeroPCMFrames: 0}
		if got := sess.PlaybackFrameCounters(); got != want {
			t.Fatalf("empty/1-byte counters = %+v, want %+v", got, want)
		}

		// Wire emission and playback.ack sequencing must be completely unchanged.
		var emittedForGen int
		for _, f := range sess.OutboundFrames() {
			if f.Generation == gen {
				emittedForGen++
			}
		}
		if emittedForGen != 2 {
			t.Fatalf("wire emitted frames = %d, want 2", emittedForGen)
		}
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V:          ProtocolVersion,
			Type:       TypePlaybackAck,
			Epoch:      ready.Epoch,
			PlaybackID: pbID,
			Generation: gen,
			Seq:        1,
			Status:     PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("HandlePlaybackAck(completed) on empty/1-byte stream: %v", err)
		}
	})

	t.Run("mixed_empty_one_byte_silent_and_nonzero", func(t *testing.T) {
		sess, ready := newCounterTestSession(t, DefaultCreditWindowFrames)
		frames := [][]byte{
			{},
			{0x01},
			syntheticSilentPCM16Frame(samplesPerFrame),
			syntheticRampPCM16Frame(samplesPerFrame, 42),
		}
		pbID, gen := startTestPlayback(t, sess, PlaybackKindReceipt, frames)

		want := PlaybackFrameCounters{EmittedPCMFrames: 2, EmittedNonzeroPCMFrames: 1}
		if got := sess.PlaybackFrameCounters(); got != want {
			t.Fatalf("mixed counters = %+v, want %+v", got, want)
		}

		// Early completion ack must still be rejected; final seq 3 must succeed.
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V:          ProtocolVersion,
			Type:       TypePlaybackAck,
			Epoch:      ready.Epoch,
			PlaybackID: pbID,
			Generation: gen,
			Seq:        1,
			Status:     PlaybackAckCompleted,
		}); err == nil {
			t.Fatal("expected early completion ack to be rejected")
		}
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V:          ProtocolVersion,
			Type:       TypePlaybackAck,
			Epoch:      ready.Epoch,
			PlaybackID: pbID,
			Generation: gen,
			Seq:        3,
			Status:     PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("HandlePlaybackAck(completed, seq=3): %v", err)
		}
		if got := sess.PlaybackFrameCounters(); got != want {
			t.Fatalf("mixed counters after ack = %+v, want %+v", got, want)
		}
	})
}

func TestPlaybackFrameCounters_CueExcludedNeitherClearsNorAdds(t *testing.T) {
	ctx := context.Background()
	const samplesPerFrame = 480
	sess, ready := newCounterTestSession(t, DefaultCreditWindowFrames)

	cueFrames := [][]byte{
		syntheticRampPCM16Frame(samplesPerFrame, 200),
		syntheticRampPCM16Frame(samplesPerFrame, 300),
	}

	// Cue before any non-cue attempt must not increment counters.
	sess.mu.Lock()
	if err := sess.emitCueFramesLocked("pre_cue", cueFrames); err != nil {
		sess.mu.Unlock()
		t.Fatalf("emitCueFramesLocked(pre_cue): %v", err)
	}
	sess.mu.Unlock()

	if got := sess.PlaybackFrameCounters(); got != (PlaybackFrameCounters{}) {
		t.Fatalf("counters after pre-cue = %+v, want zero", got)
	}

	// Non-cue attempt counts 3/3.
	replyFrames := [][]byte{
		syntheticRampPCM16Frame(samplesPerFrame, 1000),
		syntheticRampPCM16Frame(samplesPerFrame, 1100),
		syntheticRampPCM16Frame(samplesPerFrame, 1200),
	}
	pbID, gen := startTestPlayback(t, sess, PlaybackKindReceipt, replyFrames)
	want := PlaybackFrameCounters{EmittedPCMFrames: 3, EmittedNonzeroPCMFrames: 3}
	if got := sess.PlaybackFrameCounters(); got != want {
		t.Fatalf("counters after non-cue attempt = %+v, want %+v", got, want)
	}

	// Complete non-cue attempt.
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V:          ProtocolVersion,
		Type:       TypePlaybackAck,
		Epoch:      ready.Epoch,
		PlaybackID: pbID,
		Generation: gen,
		Seq:        2,
		Status:     PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("HandlePlaybackAck(completed): %v", err)
	}

	// Cue after non-cue attempt must NEITHER clear NOR add to counters.
	sess.mu.Lock()
	if err := sess.emitCueFramesLocked("post_cue", cueFrames); err != nil {
		sess.mu.Unlock()
		t.Fatalf("emitCueFramesLocked(post_cue): %v", err)
	}
	// Direct guard check: FrameFlagCue and PlaybackKindCue on record/reset helpers.
	cuePB := &activePlaybackState{
		PlaybackID: "pb_cue_direct",
		Generation: gen + 99,
		Kind:       PlaybackKindCue,
		StartSeq:   0,
	}
	sess.resetPlaybackFrameCountersLocked(cuePB)
	sess.recordPlaybackFrameQueuedLocked(cuePB, AudioFrame{
		Version:    ProtocolVersion,
		Kind:       FrameKindPlayback,
		Flags:      FrameFlagCue,
		Generation: cuePB.Generation,
		Sequence:   0,
		Payload:    cueFrames[0],
	})
	sess.mu.Unlock()

	if got := sess.PlaybackFrameCounters(); got != want {
		t.Fatalf("counters after post-cue = %+v, want %+v (cue must neither clear nor add)", got, want)
	}
}

func TestPlaybackFrameCounters_StaleAndFutureGenerationExcluded(t *testing.T) {
	const samplesPerFrame = 480
	sess, _ := newCounterTestSession(t, 2)

	// Advance generation with an initial attempt so active generation >= 2.
	startTestPlayback(t, sess, PlaybackKindReceipt, [][]byte{
		syntheticRampPCM16Frame(samplesPerFrame, 10),
	})
	// Second attempt (active generation G >= 2), credit window 2 of 4 frames.
	_, gen := startTestPlayback(t, sess, PlaybackKindReceipt, [][]byte{
		syntheticRampPCM16Frame(samplesPerFrame, 100),
		syntheticRampPCM16Frame(samplesPerFrame, 200),
		syntheticRampPCM16Frame(samplesPerFrame, 300),
		syntheticRampPCM16Frame(samplesPerFrame, 400),
	})
	if gen < 2 {
		t.Fatalf("expected active generation >= 2, got %d", gen)
	}

	want := PlaybackFrameCounters{EmittedPCMFrames: 2, EmittedNonzeroPCMFrames: 2}
	if got := sess.PlaybackFrameCounters(); got != want {
		t.Fatalf("initial active counters = %+v, want %+v", got, want)
	}

	sess.mu.Lock()
	activePB := sess.activePlayback
	payload := syntheticRampPCM16Frame(samplesPerFrame, 999)

	// Stale generation (gen - 1) must be excluded.
	sess.recordPlaybackFrameQueuedLocked(activePB, AudioFrame{
		Version:    ProtocolVersion,
		Kind:       FrameKindPlayback,
		StreamID:   activePB.StreamID,
		Epoch:      sess.epoch,
		Generation: gen - 1,
		Sequence:   2,
		Payload:    payload,
	})
	// Future generation (gen + 1) must be excluded.
	sess.recordPlaybackFrameQueuedLocked(activePB, AudioFrame{
		Version:    ProtocolVersion,
		Kind:       FrameKindPlayback,
		StreamID:   activePB.StreamID,
		Epoch:      sess.epoch,
		Generation: gen + 1,
		Sequence:   2,
		Payload:    payload,
	})
	// Mismatched playback state pointer (stale attempt object) must be excluded.
	stalePB := &activePlaybackState{
		PlaybackID: activePB.PlaybackID,
		Generation: gen,
		Kind:       PlaybackKindReceipt,
		StartSeq:   0,
	}
	sess.recordPlaybackFrameQueuedLocked(stalePB, AudioFrame{
		Version:    ProtocolVersion,
		Kind:       FrameKindPlayback,
		StreamID:   activePB.StreamID,
		Epoch:      sess.epoch,
		Generation: gen,
		Sequence:   2,
		Payload:    payload,
	})
	// FrameFlagCue on active non-cue playback must be excluded.
	sess.recordPlaybackFrameQueuedLocked(activePB, AudioFrame{
		Version:    ProtocolVersion,
		Kind:       FrameKindPlayback,
		Flags:      FrameFlagCue,
		StreamID:   activePB.StreamID,
		Epoch:      sess.epoch,
		Generation: gen,
		Sequence:   2,
		Payload:    payload,
	})
	sess.mu.Unlock()

	if got := sess.PlaybackFrameCounters(); got != want {
		t.Fatalf("counters after stale/future/cue controls = %+v, want %+v", got, want)
	}
}

func TestPlaybackFrameCounters_DuplicateSequenceCountedOnce(t *testing.T) {
	const samplesPerFrame = 480
	sess, _ := newCounterTestSession(t, 2)

	// Start with 1 empty frame (seq 0) + 1 nonzero frame (seq 1) + 2 pending frames (seq 2, 3).
	_, gen := startTestPlayback(t, sess, PlaybackKindReceipt, [][]byte{
		{},
		syntheticRampPCM16Frame(samplesPerFrame, 100),
		syntheticRampPCM16Frame(samplesPerFrame, 200),
		syntheticRampPCM16Frame(samplesPerFrame, 300),
	})

	// seq 0 was empty (excluded), seq 1 was nonzero -> 1/1.
	want := PlaybackFrameCounters{EmittedPCMFrames: 1, EmittedNonzeroPCMFrames: 1}
	if got := sess.PlaybackFrameCounters(); got != want {
		t.Fatalf("initial counters = %+v, want %+v", got, want)
	}

	sess.mu.Lock()
	activePB := sess.activePlayback
	payload := syntheticRampPCM16Frame(samplesPerFrame, 777)

	// Duplicate seq 1 and older seq 0 (even with nonzero payload) must be ignored.
	for _, dupSeq := range []uint64{0, 1, 1} {
		sess.recordPlaybackFrameQueuedLocked(activePB, AudioFrame{
			Version:    ProtocolVersion,
			Kind:       FrameKindPlayback,
			StreamID:   activePB.StreamID,
			Epoch:      sess.epoch,
			Generation: gen,
			Sequence:   dupSeq,
			Payload:    payload,
		})
	}
	sess.mu.Unlock()

	if got := sess.PlaybackFrameCounters(); got != want {
		t.Fatalf("counters after duplicate sequences = %+v, want %+v", got, want)
	}

	// Next unseen sequence (seq 2) counts once; duplicating seq 2 is ignored.
	sess.mu.Lock()
	sess.recordPlaybackFrameQueuedLocked(activePB, AudioFrame{
		Version:    ProtocolVersion,
		Kind:       FrameKindPlayback,
		StreamID:   activePB.StreamID,
		Epoch:      sess.epoch,
		Generation: gen,
		Sequence:   2,
		Payload:    payload,
	})
	sess.recordPlaybackFrameQueuedLocked(activePB, AudioFrame{
		Version:    ProtocolVersion,
		Kind:       FrameKindPlayback,
		StreamID:   activePB.StreamID,
		Epoch:      sess.epoch,
		Generation: gen,
		Sequence:   2,
		Payload:    payload,
	})
	sess.mu.Unlock()

	wantAfter := PlaybackFrameCounters{EmittedPCMFrames: 2, EmittedNonzeroPCMFrames: 2}
	if got := sess.PlaybackFrameCounters(); got != wantAfter {
		t.Fatalf("counters after seq 2 + dup seq 2 = %+v, want %+v", got, wantAfter)
	}
}

func TestPlaybackFrameCounters_SameIDResumeAtNonzeroStartSeq(t *testing.T) {
	ctx := context.Background()
	const samplesPerFrame = 480
	sess, _ := newCounterTestSession(t, 4)

	frames := [][]byte{
		syntheticRampPCM16Frame(samplesPerFrame, 100), // seq 0
		syntheticRampPCM16Frame(samplesPerFrame, 200), // seq 1
		syntheticRampPCM16Frame(samplesPerFrame, 300), // seq 2
		syntheticRampPCM16Frame(samplesPerFrame, 400), // seq 3 (resume startSeq)
		syntheticSilentPCM16Frame(samplesPerFrame),    // seq 4 (silent)
		syntheticRampPCM16Frame(samplesPerFrame, 600), // seq 5
	}
	pbID, gen1 := startTestPlayback(t, sess, PlaybackKindReply, frames)

	// Initial window of 4 queues seq 0..3 (all nonzero).
	wantBefore := PlaybackFrameCounters{EmittedPCMFrames: 4, EmittedNonzeroPCMFrames: 4}
	if got := sess.PlaybackFrameCounters(); got != wantBefore {
		t.Fatalf("counters before disconnect = %+v, want %+v", got, wantBefore)
	}

	// Transport drops; last attempt totals remain readable until resume.
	sess.Disconnect()
	if got := sess.PlaybackFrameCounters(); got != wantBefore {
		t.Fatalf("counters after disconnect = %+v, want %+v", got, wantBefore)
	}

	// Reconnect with LastAckedSeq=2 -> Hub resumes SAME playback_id at startSeq=3, gen2=gen1+1.
	sess.BeginTransportConnect()
	ready2, err := sess.HandleHello(ctx, SessionHelloMessage{
		V:                     ProtocolVersion,
		Type:                  TypeSessionHello,
		ClientKind:            ClientKindWeb,
		Audio:                 DefaultAudioFormat(),
		RequestedCreditWindow: 4,
		Cursor: &PlaybackCursor{
			PlaybackID:   pbID,
			Generation:   gen1,
			LastAckedSeq: 2,
			CommittedSeq: 2,
			BufferedSeq:  2,
		},
	})
	if err != nil {
		t.Fatalf("reconnect HandleHello: %v", err)
	}

	sess.mu.Lock()
	activePB := sess.activePlayback
	if activePB == nil {
		sess.mu.Unlock()
		t.Fatal("expected resumed activePlayback after reconnect")
	}
	resumedID := activePB.PlaybackID
	gen2 := activePB.Generation
	startSeq := activePB.StartSeq
	sess.mu.Unlock()

	if resumedID != pbID {
		t.Fatalf("resumed PlaybackID = %q, want same ID %q", resumedID, pbID)
	}
	if gen2 <= gen1 {
		t.Fatalf("resumed Generation = %d, want > %d", gen2, gen1)
	}
	if startSeq != 3 {
		t.Fatalf("resumed StartSeq = %d, want 3", startSeq)
	}

	// Resumed attempt queued seq 3 (nonzero), seq 4 (silent), seq 5 (nonzero) -> 3 total, 2 nonzero.
	// Attempt 1's 4 frames must NOT bleed into the resumed attempt's counters.
	wantResumed := PlaybackFrameCounters{EmittedPCMFrames: 3, EmittedNonzeroPCMFrames: 2}
	if got := sess.PlaybackFrameCounters(); got != wantResumed {
		t.Fatalf("resumed counters = %+v, want %+v", got, wantResumed)
	}

	// Controls on resumed attempt: below startSeq (seq 2), duplicate seq 3,
	// stale gen1, and future gen2+1 must all be excluded.
	sess.mu.Lock()
	payload := syntheticRampPCM16Frame(samplesPerFrame, 888)
	for _, ctrl := range []struct {
		gen uint64
		seq uint64
	}{
		{gen: gen2, seq: 2},     // below startSeq
		{gen: gen2, seq: 3},     // duplicate startSeq
		{gen: gen1, seq: 6},     // stale generation
		{gen: gen2 + 1, seq: 6}, // future generation
	} {
		sess.recordPlaybackFrameQueuedLocked(activePB, AudioFrame{
			Version:    ProtocolVersion,
			Kind:       FrameKindPlayback,
			StreamID:   activePB.StreamID,
			Epoch:      sess.epoch,
			Generation: ctrl.gen,
			Sequence:   ctrl.seq,
			Payload:    payload,
		})
	}
	sess.mu.Unlock()

	if got := sess.PlaybackFrameCounters(); got != wantResumed {
		t.Fatalf("resumed counters after controls = %+v, want %+v", got, wantResumed)
	}

	// Completion ack on resumed generation succeeds and retains counters.
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V:          ProtocolVersion,
		Type:       TypePlaybackAck,
		Epoch:      ready2.Epoch,
		PlaybackID: resumedID,
		Generation: gen2,
		Seq:        5,
		Status:     PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("HandlePlaybackAck(completed) on resumed stream: %v", err)
	}
	if got := sess.PlaybackFrameCounters(); got != wantResumed {
		t.Fatalf("resumed counters after completion = %+v, want %+v", got, wantResumed)
	}
}

func TestPlaybackFrameCounters_MultiAttemptResetRetentionAndTeardown(t *testing.T) {
	ctx := context.Background()
	const samplesPerFrame = 480
	sess, ready := newCounterTestSession(t, 2)

	// Attempt 1: 2 nonzero frames (drains fully in window=2), completes.
	pb1, gen1 := startTestPlayback(t, sess, PlaybackKindReceipt, [][]byte{
		syntheticRampPCM16Frame(samplesPerFrame, 100),
		syntheticRampPCM16Frame(samplesPerFrame, 200),
	})
	want1 := PlaybackFrameCounters{EmittedPCMFrames: 2, EmittedNonzeroPCMFrames: 2}
	if got := sess.PlaybackFrameCounters(); got != want1 {
		t.Fatalf("attempt 1 active = %+v, want %+v", got, want1)
	}
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready.Epoch,
		PlaybackID: pb1, Generation: gen1, Seq: 1, Status: PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("attempt 1 completed ack: %v", err)
	}
	if got := sess.PlaybackFrameCounters(); got != want1 {
		t.Fatalf("attempt 1 after completion = %+v, want %+v", got, want1)
	}

	// Attempt 2 (forced partial flush): 6 nonzero frames with credit window 2.
	// Only 2 frames are queued before interruption -> strict inequality 2 < 6.
	pb2, gen2 := startTestPlayback(t, sess, PlaybackKindReceipt, [][]byte{
		syntheticRampPCM16Frame(samplesPerFrame, 10),
		syntheticRampPCM16Frame(samplesPerFrame, 20),
		syntheticRampPCM16Frame(samplesPerFrame, 30),
		syntheticRampPCM16Frame(samplesPerFrame, 40),
		syntheticRampPCM16Frame(samplesPerFrame, 50),
		syntheticRampPCM16Frame(samplesPerFrame, 60),
	})
	want2 := PlaybackFrameCounters{EmittedPCMFrames: 2, EmittedNonzeroPCMFrames: 2}
	if got := sess.PlaybackFrameCounters(); got != want2 {
		t.Fatalf("attempt 2 partial flush = %+v, want %+v", got, want2)
	}
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready.Epoch,
		PlaybackID: pb2, Generation: gen2, Seq: 0, Status: PlaybackAckInterrupted,
	}); err != nil {
		t.Fatalf("attempt 2 interrupted ack: %v", err)
	}
	// Totals remain readable after interruption until next accepted non-cue start.
	if got := sess.PlaybackFrameCounters(); got != want2 {
		t.Fatalf("attempt 2 after interruption = %+v, want %+v", got, want2)
	}

	// Attempt 3: 1 silent + 1 nonzero frame (drains fully before interruption).
	// Strict reset from Attempt 2; interrupted counts equal total frames when drain finished first.
	pb3, gen3 := startTestPlayback(t, sess, PlaybackKindReceipt, [][]byte{
		syntheticSilentPCM16Frame(samplesPerFrame),
		syntheticRampPCM16Frame(samplesPerFrame, 500),
	})
	want3 := PlaybackFrameCounters{EmittedPCMFrames: 2, EmittedNonzeroPCMFrames: 1}
	if got := sess.PlaybackFrameCounters(); got != want3 {
		t.Fatalf("attempt 3 active = %+v, want %+v", got, want3)
	}
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready.Epoch,
		PlaybackID: pb3, Generation: gen3, Seq: 0, Status: PlaybackAckInterrupted,
	}); err != nil {
		t.Fatalf("attempt 3 interrupted ack: %v", err)
	}
	if got := sess.PlaybackFrameCounters(); got != want3 {
		t.Fatalf("attempt 3 after interruption = %+v, want %+v", got, want3)
	}

	// Rejected playback start must NOT clear Attempt 3's retained totals.
	sess.SetPlaybackStartCheck(func(PlaybackKind, []string) error {
		return errors.New("rejected_for_test")
	})
	sess.mu.Lock()
	err := sess.beginPlaybackWithFramesLocked(PlaybackKindReceipt, nil, "rejected", [][]byte{
		syntheticRampPCM16Frame(samplesPerFrame, 1),
	}, captionCorrelation{})
	sess.mu.Unlock()
	if err == nil {
		t.Fatal("expected playbackStartCheck to reject start")
	}
	if got := sess.PlaybackFrameCounters(); got != want3 {
		t.Fatalf("counters after rejected start = %+v, want %+v", got, want3)
	}
	sess.SetPlaybackStartCheck(nil)

	// Failed emitFrameLocked (oversized payload > MaxAudioFramePayloadBytes) must not count.
	oversized := make([]byte, MaxAudioFramePayloadBytes+2)
	oversized[0] = 1
	startTestPlayback(t, sess, PlaybackKindReceipt, [][]byte{
		syntheticRampPCM16Frame(samplesPerFrame, 7),
		oversized,
	})
	wantAfterEncodeErr := PlaybackFrameCounters{EmittedPCMFrames: 1, EmittedNonzeroPCMFrames: 1}
	if got := sess.PlaybackFrameCounters(); got != wantAfterEncodeErr {
		t.Fatalf("counters after encode failure = %+v, want %+v", got, wantAfterEncodeErr)
	}

	// Session teardown clears counters to zero.
	sess.Close()
	if got := sess.PlaybackFrameCounters(); got != (PlaybackFrameCounters{}) {
		t.Fatalf("counters after Close() = %+v, want zero", got)
	}
}
