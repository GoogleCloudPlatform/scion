// Offline R2 rehearsal Session tests for ptone/scion#12717: a recall playback
// re-authorization check that is still in flight never authorizes a refill.
// Compiled into pkg/voiceproto only via `go test -overlay`, together with the
// R1 Session test file whose rig (newR1sRig) they reuse; never committed.

package voiceproto

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// r2sGate blocks the n-th CheckAccess call until release is called.
type r2sGate struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func r2sBlockCheck(t *testing.T, r *r1sRig, n int) *r2sGate {
	t.Helper()
	g := &r2sGate{started: make(chan struct{}), release: make(chan struct{})}
	r.rec.mu.Lock()
	r.rec.onCheck = func(call int) {
		if call == n {
			close(g.started)
			<-g.release
		}
	}
	r.rec.mu.Unlock()
	t.Cleanup(g.open)
	return g
}

func (g *r2sGate) open() { g.once.Do(func() { close(g.release) }) }

func (g *r2sGate) waitStarted(t *testing.T) {
	t.Helper()
	select {
	case <-g.started:
	case <-time.After(5 * time.Second):
		t.Fatalf("check never started")
	}
}

// r2sPendingTicker starts a ticker-style check (minInterval 0) that blocks in
// CheckAccess, and returns its eventual result.
func r2sPendingTicker(t *testing.T, r *r1sRig) (*r2sGate, <-chan RecallPlaybackRevalidation) {
	t.Helper()
	g := r2sBlockCheck(t, r, r.rec.callCount()+1)
	done := make(chan RecallPlaybackRevalidation, 1)
	go func() { done <- r.s.RevalidateRecallPlayback(context.Background(), 0) }()
	g.waitStarted(t)
	return g, done
}

func r2sResult(t *testing.T, ch <-chan RecallPlaybackRevalidation) RecallPlaybackRevalidation {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(5 * time.Second):
		t.Fatalf("revalidation never returned")
		return ""
	}
}

func r2sLastAcked(r *r1sRig) int64 {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	if r.s.activePlayback == nil {
		return -1
	}
	return r.s.activePlayback.LastAckedSeq
}

// While a ticker check is pending, the ack path neither starts a second check
// nor reports the in-flight start as fresh, and the ack refills nothing.
func r2sAckDuringPending(t *testing.T, r *r1sRig, seq int64) {
	t.Helper()
	checks := r.rec.callCount()
	if got := r.s.RevalidateRecallPlayback(context.Background(), time.Second); got != RecallPlaybackPending {
		t.Fatalf("ack-path revalidate during pending check = %s, want pending", got)
	}
	if err := r.ack(t, seq); err != nil {
		t.Fatalf("ack %d during pending check: %v", seq, err)
	}
	if _, bins := r.s.DrainOutbound(); len(bins) != 0 {
		t.Fatalf("ack %d refilled %d frames while the check was pending", seq, len(bins))
	}
	if got := r2sLastAcked(r); got != seq {
		t.Fatalf("LastAckedSeq = %d, want %d (ack must be recorded)", got, seq)
	}
	if got := r.rec.callCount(); got != checks {
		t.Fatalf("ack path started %d extra checks while one was pending", got-checks)
	}
}

func TestVM12717R2Session_PendingCheckFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*r1sRecaller)
	}{
		{"denial", func(rec *r1sRecaller) { rec.set(true, nil) }},
		{"error", func(rec *r1sRecaller) { rec.set(false, errors.New("store down")) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newR1sRig(t, 40, "The designer said "+r1sBody)
			r.clock.Advance(time.Second)
			tc.set(r.rec)
			g, done := r2sPendingTicker(t, r)
			r2sAckDuringPending(t, r, 3)
			g.open()
			if got := r2sResult(t, done); got != RecallPlaybackInterrupted {
				t.Fatalf("ticker result = %s, want interrupted", got)
			}
			msgs, bins := r.s.DrainOutbound()
			ends := r1sEnds(msgs)
			if len(bins) != 0 || len(ends) != 1 || ends[0].Reason != PlaybackEndCancelled {
				t.Fatalf("after %s: frames=%d ends=%+v, want 0 frames and one cancel", tc.name, len(bins), ends)
			}
			if srcs := answerSources(msgs); len(srcs) != 1 || srcs[0].State != AnswerSourceAccessChanged {
				t.Fatalf("answer.source = %+v, want access_changed", srcs)
			}
			if err := r.ack(t, 4); err != nil {
				t.Fatalf("late ack: %v", err)
			}
			if late, lateBins := r.s.DrainOutbound(); len(late) != 0 || len(lateBins) != 0 {
				t.Fatalf("late ack produced %d msgs, %d frames", len(late), len(lateBins))
			}
		})
	}
}

func TestVM12717R2Session_TimeoutFailsClosed(t *testing.T) {
	r := newR1sRig(t, 40, "The designer said "+r1sBody)
	r.s.SetRecallPlaybackCheckTimeout(300 * time.Millisecond)
	r.clock.Advance(time.Second)
	// The check never returns on its own (it ignores its context); allowed if
	// it ever did.
	g := r2sBlockCheck(t, r, r.rec.callCount()+1)
	begun := time.Now()
	done := make(chan RecallPlaybackRevalidation, 1)
	go func() { done <- r.s.RevalidateRecallPlayback(context.Background(), 0) }()
	g.waitStarted(t)
	r2sAckDuringPending(t, r, 3)
	got := r2sResult(t, done)
	elapsed := time.Since(begun)
	t.Logf("OBSERVED timeout result=%s elapsed=%s timeout=300ms", got, elapsed)
	if got != RecallPlaybackInterrupted {
		t.Fatalf("timed-out check = %s, want interrupted", got)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("timed-out check held the caller %s", elapsed)
	}
	msgs, bins := r.s.DrainOutbound()
	if len(bins) != 0 || len(r1sEnds(msgs)) != 1 {
		t.Fatalf("timeout: frames=%d ends=%+v, want 0 frames and one cancel", len(bins), r1sEnds(msgs))
	}
	// The late positive answer of the abandoned call changes nothing.
	g.open()
	time.Sleep(20 * time.Millisecond)
	if late, lateBins := r.s.DrainOutbound(); len(late) != 0 || len(lateBins) != 0 {
		t.Fatalf("late check result produced %d msgs, %d frames", len(late), len(lateBins))
	}
}

func TestVM12717R2Session_PositiveRecoveryReleasesHeldCredit(t *testing.T) {
	r := newR1sRig(t, 40, "The designer said "+r1sBody)
	r.clock.Advance(time.Second)
	g, done := r2sPendingTicker(t, r)
	r2sAckDuringPending(t, r, 3)
	r2sAckDuringPending(t, r, 7)
	r.clock.Advance(400 * time.Millisecond) // the check is slow
	completedAt := r.clock.Now()
	g.open()
	if got := r2sResult(t, done); got != RecallPlaybackAllowed {
		t.Fatalf("ticker result = %s, want allowed", got)
	}
	_, bins := r.s.DrainOutbound()
	// Independent expectation: the window refills to LastAckedSeq(7) + 12.
	if len(bins) != 7+1 {
		t.Fatalf("released %d frames, want 8 (seq 12..19)", len(bins))
	}
	// Freshness is measured from completion, not from the start of the check.
	r.clock.Advance(900 * time.Millisecond)
	if got := r.s.RevalidateRecallPlayback(context.Background(), time.Second); got != RecallPlaybackRecent {
		t.Fatalf("revalidate 900ms after completion (%s) = %s, want recent", completedAt.Format(time.RFC3339Nano), got)
	}
	if err := r.ack(t, 10); err != nil {
		t.Fatal(err)
	}
	if _, more := r.s.DrainOutbound(); len(more) != 3 {
		t.Fatalf("ack after recovery refilled %d frames, want 3", len(more))
	}
	msgs, _ := r.s.DrainOutbound()
	for _, e := range r1sEnds(msgs) {
		if e.Reason == PlaybackEndCancelled {
			t.Fatalf("positive check cancelled playback")
		}
	}
}

func TestVM12717R2Session_StopDuringPendingCheck(t *testing.T) {
	r := newR1sRig(t, 40, "The designer said "+r1sBody)
	r.clock.Advance(time.Second)
	r.rec.set(true, nil)
	g, done := r2sPendingTicker(t, r)
	// The client stops playback while the check is blocked: it must not wait.
	stopped := make(chan error, 1)
	go func() {
		stopped <- r.s.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: r.epoch,
			PlaybackID: r.pb.PlaybackID, Generation: r.pb.Generation, Seq: 2, Status: PlaybackAckInterrupted,
		})
	}()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("stop: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatalf("stop blocked behind a pending access check")
	}
	r.s.DrainOutbound()
	g.open()
	if got := r2sResult(t, done); got != RecallPlaybackSuperseded {
		t.Fatalf("result after stop = %s, want superseded", got)
	}
	msgs, bins := r.s.DrainOutbound()
	if len(msgs) != 0 || len(bins) != 0 {
		t.Fatalf("denial after stop emitted %d msgs (%+v), %d frames", len(msgs), msgs, len(bins))
	}
}

func TestVM12717R2Session_SuccessorPlaybackDuringPendingCheck(t *testing.T) {
	for _, revoked := range []bool{true, false} {
		name := map[bool]string{true: "denial", false: "positive"}[revoked]
		t.Run(name, func(t *testing.T) {
			r := newR1sRig(t, 40, "The designer said "+r1sBody)
			r.clock.Advance(time.Second)
			r.rec.set(revoked, nil)
			g, done := r2sPendingTicker(t, r)
			frames := make([][]byte, 30)
			for i := range frames {
				frames[i] = []byte{1, 0, 1, 0}
			}
			r.s.mu.Lock()
			r.s.stopActivePlaybackLocked(stopPlaybackOptions{emitCancel: true, timelineDetail: "test_user_moved_on"})
			if err := r.s.beginPlaybackWithFramesLocked(PlaybackKindReceipt, nil, "Sent.", frames, captionCorrelation{UtteranceID: "u_next"}); err != nil {
				r.s.mu.Unlock()
				t.Fatal(err)
			}
			succ := r.s.activePlayback
			r.s.mu.Unlock()
			r.s.DrainOutbound()
			g.open()
			if got := r2sResult(t, done); got != RecallPlaybackSuperseded {
				t.Fatalf("result = %s, want superseded", got)
			}
			msgs, bins := r.s.DrainOutbound()
			if len(msgs) != 0 || len(bins) != 0 {
				t.Fatalf("stale result touched successor: %d msgs, %d frames", len(msgs), len(bins))
			}
			if err := r.s.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
				V: ProtocolVersion, Type: TypePlaybackAck, Epoch: r.epoch,
				PlaybackID: succ.PlaybackID, Generation: succ.Generation, Seq: 5, Status: PlaybackAckProgress,
			}); err != nil {
				t.Fatalf("successor ack: %v", err)
			}
			if _, more := r.s.DrainOutbound(); len(more) != 6 {
				t.Fatalf("successor refill = %d frames, want 6", len(more))
			}
		})
	}
}

func TestVM12717R2Session_ConcurrentRechecksCoalesce(t *testing.T) {
	r := newR1sRig(t, 40, "The designer said "+r1sBody)
	r.clock.Advance(time.Second)
	r.rec.set(true, nil)
	g, done := r2sPendingTicker(t, r)
	checks := r.rec.callCount()
	var wg sync.WaitGroup
	results := make(chan RecallPlaybackRevalidation, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			min := time.Duration(0)
			if i%2 == 1 {
				min = time.Second
			}
			results <- r.s.RevalidateRecallPlayback(context.Background(), min)
		}(i)
	}
	wg.Wait()
	close(results)
	for res := range results {
		if res != RecallPlaybackPending {
			t.Fatalf("concurrent revalidate = %s, want pending", res)
		}
	}
	if got := r.rec.callCount(); got != checks {
		t.Fatalf("%d extra checks started while one was pending", got-checks)
	}
	g.open()
	if got := r2sResult(t, done); got != RecallPlaybackInterrupted {
		t.Fatalf("result = %s, want interrupted", got)
	}
	msgs, _ := r.s.DrainOutbound()
	if len(r1sEnds(msgs)) != 1 || len(answerSources(msgs)) != 1 {
		t.Fatalf("ends=%d sources=%d, want one cancel", len(r1sEnds(msgs)), len(answerSources(msgs)))
	}
}

func TestVM12717R2Session_AbandonedCheckForcesRecheck(t *testing.T) {
	r := newR1sRig(t, 40, "The designer said "+r1sBody)
	r.clock.Advance(time.Second)
	g := r2sBlockCheck(t, r, r.rec.callCount()+1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan RecallPlaybackRevalidation, 1)
	go func() { done <- r.s.RevalidateRecallPlayback(ctx, 0) }()
	g.waitStarted(t)
	cancel()
	if got := r2sResult(t, done); got != RecallPlaybackAbandoned {
		t.Fatalf("result = %s, want abandoned", got)
	}
	msgs, bins := r.s.DrainOutbound()
	if len(r1sEnds(msgs)) != 0 || len(bins) != 0 {
		t.Fatalf("abandoned check emitted ends=%+v frames=%d", r1sEnds(msgs), len(bins))
	}
	g.open()
	// Even within the interval, the next ack-path revalidation checks again.
	checks := r.rec.callCount()
	if got := r.s.RevalidateRecallPlayback(context.Background(), time.Hour); got != RecallPlaybackAllowed {
		t.Fatalf("revalidate after abandon = %s, want allowed (a fresh check)", got)
	}
	if r.rec.callCount() != checks+1 {
		t.Fatalf("no fresh check after abandon")
	}
}

func TestVM12717R2Session_StaleEpochResultIsDiscarded(t *testing.T) {
	r := newR1sRig(t, 40, "The designer said "+r1sBody)
	r.clock.Advance(time.Second)
	run, res := r.s.BeginRecallPlaybackRevalidation(0)
	if run == nil || res != RecallPlaybackPending {
		t.Fatalf("begin = %v/%s, want a pending check", run != nil, res)
	}
	r.s.mu.Lock()
	pb := r.s.activePlayback
	token := pb.RecallAccess.checking
	r.s.epoch++ // as on a reconnect that retained the playback
	got := r.s.finishRecallPlaybackCheckLocked(pb, recallPlaybackFence{epoch: r.s.epoch - 1, playbackID: pb.PlaybackID, generation: pb.Generation}, token, recallCheckAllowed)
	held := recallRefillHeldLocked(pb)
	stale := pb.RecallAccess.lastAllowedAt.IsZero()
	r.s.epoch--
	r.s.mu.Unlock()
	if got != RecallPlaybackSuperseded || held || !stale {
		t.Fatalf("stale-epoch result = %s held=%v forcedRecheck=%v, want superseded, released, forced recheck", got, held, stale)
	}
	if _, bins := r.s.DrainOutbound(); len(bins) != 0 {
		t.Fatalf("stale-epoch allowed refilled %d frames", len(bins))
	}
	// A second result for the same token is ignored.
	r.s.mu.Lock()
	again := r.s.finishRecallPlaybackCheckLocked(pb, recallPlaybackFence{epoch: r.s.epoch, playbackID: pb.PlaybackID, generation: pb.Generation}, token, recallCheckDenied)
	r.s.mu.Unlock()
	if again != RecallPlaybackSuperseded {
		t.Fatalf("duplicate result = %s, want superseded", again)
	}
	_ = run // never run: the test drives the finish step directly
}
