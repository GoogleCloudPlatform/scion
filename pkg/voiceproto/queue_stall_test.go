package voiceproto

import (
	"context"
	"testing"
)

// TestQueueAdvancesAfterTranscriptRejection: a reply arriving while an earlier
// reply is synthesizing must start once that earlier reply fails transcript
// verification, without retrying the failed card.
func TestQueueAdvancesAfterTranscriptRejection(t *testing.T) {
	runQueueAfterRejection(t, false)
}

// TestQueueHeldReplyNotDrainedAfterTranscriptRejection: manual-selection
// replies stay held after a transcript rejection.
func TestQueueHeldReplyNotDrainedAfterTranscriptRejection(t *testing.T) {
	runQueueAfterRejection(t, true)
}

func runQueueAfterRejection(t *testing.T, held bool) {
	t.Helper()
	p := newControllableSynthProvider()
	p.transcriptFn = func(id, body string) string {
		if id == "old" {
			return "wholly unrelated speech"
		}
		return body
	}
	release := p.holdRef("old")
	defer release()
	s, _ := newCardPlaySession(t, p, true)
	deliver := func(id string) error {
		return s.DeliverDelayedReply(context.Background(), IncomingReply{MessageID: id, Sender: "garden", Project: "red", Summary: "The roses have bloomed.", FrameCount: 3})
	}
	done := make(chan error, 1)
	go func() { done <- deliver("old") }()
	for id := range p.entered {
		if id == "old" {
			break
		}
	}
	if err := deliver("fresh"); err != nil {
		t.Fatal(err)
	}
	if held {
		s.mu.Lock()
		s.replies["fresh"].AwaitExplicitSelection = true
		s.mu.Unlock()
	}
	callsBefore := p.synthCalls.Load()
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if got := s.replies["old"].PlaybackState; got != CardPlaybackSpeechFailed {
		t.Fatalf("old state = %v, want speech_failed", got)
	}
	if held {
		if s.activePlayback != nil || s.activeSynthID != 0 || p.synthCalls.Load() != callsBefore {
			t.Fatalf("held reply drained: activePlayback=%v synthCalls=%d->%d", s.activePlayback != nil, callsBefore, p.synthCalls.Load())
		}
		return
	}
	if s.replies["fresh"].PlaybackState == CardPlaybackQueued && s.activePlayback == nil && s.activeSynthID == 0 {
		t.Fatalf("fresh reply stalled in queue with nothing active")
	}
	if s.activePlayback == nil || len(s.activePlayback.MessageIDs) != 1 || s.activePlayback.MessageIDs[0] != "fresh" {
		t.Fatalf("expected fresh to be playing, activePlayback=%+v", s.activePlayback)
	}
}
