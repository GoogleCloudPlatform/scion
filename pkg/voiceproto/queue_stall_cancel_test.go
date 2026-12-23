package voiceproto

import (
	"context"
	"testing"
)

// TestQueueNotCascadeFailedAfterCancelledContext: when the failing reply's
// context is cancelled while the session is still connected, queued replies
// must not be marked speech_failed by the queue advance.
func TestQueueNotCascadeFailedAfterCancelledContext(t *testing.T) {
	p := newControllableSynthProvider()
	releaseOld := p.holdRef("old")
	defer releaseOld()
	releaseFresh := p.holdRef("fresh")
	defer releaseFresh()
	s, _ := newCardPlaySession(t, p, true)
	deliver := func(ctx context.Context, id string) error {
		return s.DeliverDelayedReply(ctx, IncomingReply{MessageID: id, Sender: "garden", Project: "red", Summary: "The roses have bloomed.", FrameCount: 3})
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- deliver(ctx, "old") }()
	for id := range p.entered {
		if id == "old" {
			break
		}
	}
	if err := deliver(context.Background(), "fresh"); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t.Logf("old=%v fresh=%v connected=%v", s.replies["old"].PlaybackState, s.replies["fresh"].PlaybackState, s.connected)
	if got := s.replies["fresh"].PlaybackState; got == CardPlaybackSpeechFailed {
		t.Fatalf("queued reply cascaded to speech_failed after cancelled context")
	}
}
