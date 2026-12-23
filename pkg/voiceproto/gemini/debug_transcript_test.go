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

package gemini

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

type geminiDebugSink struct {
	mu     sync.Mutex
	active bool
	events []voiceproto.TurnCaptureEvent
}

func (s *geminiDebugSink) Active() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active
}

func (s *geminiDebugSink) RecordTurn(ev voiceproto.TurnCaptureEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active {
		return
	}
	s.events = append(s.events, ev)
}

func (s *geminiDebugSink) UpdatePlaybackStatus(string, voiceproto.PlaybackStatus) {}

// Scenario (a) with real Gemini loopback server: intended "Want to hear 2 more
// replies?", provider output audio transcript "Sure, go ahead." -> VerifyMismatch,
// cue_playback == ok, speech_playback == skipped (verify_rejected), and zero
// caption inference.
func TestGemini_ScenarioA_OfferAnsweredInsteadOfReadAloud(t *testing.T) {
	const (
		intended = "Want to hear 2 more replies?"
		spoken   = "Sure, go ahead."
	)
	ss := newSynthServer(t, func(string) *string { return strPtr(spoken) })
	adapter := newSynthAdapter(t, ss)

	sess, _, _ := newTestSession(t, adapter, []voiceproto.DirectoryAgent{
		{AgentID: "build-red", Project: "red", DisplayName: "Build Agent (Red)", Role: "build", Allowed: true},
	})
	sink := &geminiDebugSink{active: true}
	sess.SetDebugTranscriptSink(sink, func(reqID, msgID string) voiceproto.DebugTranscriptRefs {
		return voiceproto.DebugTranscriptRefs{
			ConnRef:  "vref-gemini0000000000000000",
			ReplyRef: "vr-gemini0000000000000000",
		}
	})

	if err := sess.DeliverDelayedReply(context.Background(), voiceproto.IncomingReply{
		MessageID: "msg_gemini_offer_a", Sender: "build-red", Project: "red", Summary: intended, FrameCount: 4,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}

	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.events) != 1 {
		t.Fatalf("captured %d events, want 1", len(sink.events))
	}
	ev := sink.events[0]
	if ev.IntendedSpeech.Status != voiceproto.TaggedStatusOK || ev.IntendedSpeech.Text == nil || !strings.Contains(*ev.IntendedSpeech.Text, intended) {
		t.Errorf("IntendedSpeech = %+v, want ok containing %q", ev.IntendedSpeech, intended)
	}
	if ev.ProviderOutputTranscript.Status != voiceproto.TaggedStatusOK || ev.ProviderOutputTranscript.Text == nil || *ev.ProviderOutputTranscript.Text != spoken {
		t.Errorf("ProviderOutputTranscript = %+v, want ok text %q", ev.ProviderOutputTranscript, spoken)
	}
	if ev.ProviderOutputTranscript.VerifyOutcome != voiceproto.VerifyOutcomeMismatch {
		t.Errorf("VerifyOutcome = %q, want %q", ev.ProviderOutputTranscript.VerifyOutcome, voiceproto.VerifyOutcomeMismatch)
	}
	if ev.ProviderOutputTranscript.ProviderFamily != "gemini" {
		t.Errorf("ProviderFamily = %q, want gemini", ev.ProviderOutputTranscript.ProviderFamily)
	}
	if ev.BrowserPlaybackStatus.CuePlayback.Status != voiceproto.PlaybackStatusOK {
		t.Errorf("CuePlayback = %+v, want ok", ev.BrowserPlaybackStatus.CuePlayback)
	}
	if ev.BrowserPlaybackStatus.SpeechPlayback.Status != voiceproto.PlaybackStatusSkipped || ev.BrowserPlaybackStatus.SpeechPlayback.Reason != voiceproto.DebugReasonVerifyRejected {
		t.Errorf("SpeechPlayback = %+v, want skipped (verify_rejected)", ev.BrowserPlaybackStatus.SpeechPlayback)
	}
	if conns, turns := ss.counts(); conns != 1 || turns != 1 {
		t.Errorf("expected 1 isolated synthesis call ($0 incremental cost), got conns=%d turns=%d", conns, turns)
	}
}

// Verify cached receipt/recall audio preserves raw provider output transcript
// on SynthesizeSpeechWithTranscript with zero extra network calls.
func TestGemini_CachedAudioPreservesTranscriptAtZeroIncrementalCost(t *testing.T) {
	ss := newSynthServer(t, func(string) *string { return strPtr("unused") })
	adapter := newSynthAdapter(t, ss)

	pcm := make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()*2)
	pcm[0] = 1
	adapter.putCachedAudioWithTranscript("req_cached_1", pcm, "Sent to build-red.")

	frames, tr, err := adapter.SynthesizeSpeechWithTranscript(
		voiceproto.WithSynthesisPurpose(context.Background(), voiceproto.SynthesisPurposeReceipt),
		"req_cached_1",
		"Sent to build-red.",
		voiceproto.DefaultAudioFormat(),
		2,
	)
	if err != nil {
		t.Fatalf("SynthesizeSpeechWithTranscript: %v", err)
	}
	if len(frames) != 2 {
		t.Fatalf("frames = %d, want 2", len(frames))
	}
	if tr != "Sent to build-red." {
		t.Fatalf("transcript = %q, want %q", tr, "Sent to build-red.")
	}
	if conns, _ := ss.counts(); conns != 0 {
		t.Fatalf("cached hit opened %d network connections, want 0", conns)
	}
}
