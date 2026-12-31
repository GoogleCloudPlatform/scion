// Offline R3 rehearsal Session tests for ptone/scion#12717: a recall playback
// re-authorization result is rechecked under the session lock, immediately
// before it is applied, against caller cancellation, the absolute check
// deadline, and the playback fences. Compiled into pkg/voiceproto only via
// `go test -overlay`, together with the R1 and R2 Session test files whose
// helpers they reuse; never committed.

package voiceproto

import (
	"context"
	"errors"
	"testing"
	"time"
)

// r3sLockWait begins a check, records a progress ack (seq 3) while it is
// pending, then takes the session lock and runs the check, so its result
// waits for the lock. It returns once CheckAccess has returned and the result
// has had time to reach the lock, with the lock still held by the caller,
// who must unlock it. started is when the check began (its deadline is
// started + the configured timeout).
func r3sLockWait(t *testing.T, r *r1sRig, ctx context.Context) (done <-chan RecallPlaybackRevalidation, started time.Time) {
	t.Helper()
	run, res := r.s.BeginRecallPlaybackRevalidation(0)
	if run == nil || res != RecallPlaybackPending {
		t.Fatalf("begin = %v/%s, want a pending check", run != nil, res)
	}
	if err := r.ack(t, 3); err != nil {
		t.Fatalf("ack during pending check: %v", err)
	}
	if _, bins := r.s.DrainOutbound(); len(bins) != 0 {
		t.Fatalf("ack refilled %d frames while the check was pending", len(bins))
	}
	returned := make(chan struct{})
	r.rec.mu.Lock()
	n := len(r.rec.calls) + 1
	r.rec.onCheck = func(call int) {
		if call == n {
			close(returned)
		}
	}
	r.rec.mu.Unlock()
	out := make(chan RecallPlaybackRevalidation, 1)
	r.s.mu.Lock()
	started = time.Now()
	go func() { out <- run(ctx) }()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		r.s.mu.Unlock()
		t.Fatalf("check never ran")
	}
	// CheckAccess returns right after its hook; give the result time to
	// leave the select and block on the session lock.
	time.Sleep(30 * time.Millisecond)
	return out, started
}

func r3sSleepUntil(t time.Time) { time.Sleep(time.Until(t)) }

func r3sNoCancel(t *testing.T, msgs []Message) {
	t.Helper()
	if ends := r1sEnds(msgs); len(ends) != 0 {
		t.Fatalf("playback ended: %+v", ends)
	}
	if srcs := answerSources(msgs); len(srcs) != 0 {
		t.Fatalf("answer.source emitted: %+v", srcs)
	}
}

// The deterministic decision table, applied under the lock.
func TestVM12717R3Session_SettleVerdictOrder(t *testing.T) {
	now := time.Date(2026, 12, 29, 23, 0, 0, 0, time.UTC)
	live := context.Background()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name          string
		parent, check context.Context
		in            recallCheckVerdict
		deadline      time.Time
		want          recallCheckVerdict
	}{
		{"allowed_before_deadline", live, live, recallCheckAllowed, now.Add(time.Millisecond), recallCheckAllowed},
		{"denied_before_deadline", live, live, recallCheckDenied, now.Add(time.Millisecond), recallCheckDenied},
		{"allowed_at_deadline", live, live, recallCheckAllowed, now, recallCheckDenied},
		{"allowed_past_deadline", live, live, recallCheckAllowed, now.Add(-time.Millisecond), recallCheckDenied},
		{"allowed_child_ended", live, cancelled, recallCheckAllowed, now.Add(time.Hour), recallCheckDenied},
		{"allowed_parent_cancelled", cancelled, cancelled, recallCheckAllowed, now.Add(time.Hour), recallCheckAbandoned},
		{"denied_parent_cancelled", cancelled, cancelled, recallCheckDenied, now.Add(time.Hour), recallCheckAbandoned},
		{"parent_cancelled_past_deadline", cancelled, cancelled, recallCheckAllowed, now.Add(-time.Second), recallCheckAbandoned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := settleRecallCheckVerdict(tc.parent, tc.check, tc.in, tc.deadline, now); got != tc.want {
				t.Fatalf("settle = %d, want %d", got, tc.want)
			}
		})
	}
}

// An affirmative result read promptly, whose application waits for the lock
// past the deadline, is denied: no refill, one cancel, access_changed.
func TestVM12717R3Session_LockWaitPastDeadlineDenies(t *testing.T) {
	r := newR1sRig(t, 40, "The designer said "+r1sBody)
	r.s.SetRecallPlaybackCheckTimeout(100 * time.Millisecond)
	done, started := r3sLockWait(t, r, context.Background())
	r3sSleepUntil(started.Add(200 * time.Millisecond))
	r.s.mu.Unlock()
	if got := r2sResult(t, done); got != RecallPlaybackInterrupted {
		t.Fatalf("result = %s, want interrupted", got)
	}
	msgs, bins := r.s.DrainOutbound()
	ends := r1sEnds(msgs)
	if len(bins) != 0 || len(ends) != 1 || ends[0].Reason != PlaybackEndCancelled {
		t.Fatalf("frames=%d ends=%+v, want 0 frames and one cancel", len(bins), ends)
	}
	if srcs := answerSources(msgs); len(srcs) != 1 || srcs[0].State != AnswerSourceAccessChanged {
		t.Fatalf("answer.source = %+v, want access_changed", srcs)
	}
	var replaced bool
	for _, m := range msgs {
		if c, ok := m.(CaptionUpdateMessage); ok && c.Text == RecallAccessChangedText && c.Interrupted {
			replaced = true
		}
	}
	if !replaced {
		t.Fatalf("no %q caption replacement", RecallAccessChangedText)
	}
	if err := r.ack(t, 4); err != nil {
		t.Fatalf("late ack: %v", err)
	}
	if late, lateBins := r.s.DrainOutbound(); len(late) != 0 || len(lateBins) != 0 {
		t.Fatalf("late ack produced %d msgs, %d frames", len(late), len(lateBins))
	}
}

// The caller disconnects while the result waits for the lock: the check is
// abandoned whatever it found and whether or not the deadline has passed. No
// frames, no cancel, and the next revalidation checks again.
func TestVM12717R3Session_DisconnectDuringLockWait(t *testing.T) {
	for _, tc := range []struct {
		name         string
		revoked      bool
		err          error
		pastDeadline bool
	}{
		{"allowed", false, nil, false},
		{"denied", true, nil, false},
		{"error", false, errors.New("store down"), false},
		{"allowed_past_deadline", false, nil, true},
		{"denied_past_deadline", true, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newR1sRig(t, 40, "The designer said "+r1sBody)
			r.s.SetRecallPlaybackCheckTimeout(100 * time.Millisecond)
			r.rec.set(tc.revoked, tc.err)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done, started := r3sLockWait(t, r, ctx)
			cancel()
			if tc.pastDeadline {
				r3sSleepUntil(started.Add(200 * time.Millisecond))
			}
			r.s.mu.Unlock()
			if got := r2sResult(t, done); got != RecallPlaybackAbandoned {
				t.Fatalf("result = %s, want abandoned", got)
			}
			msgs, bins := r.s.DrainOutbound()
			if len(bins) != 0 {
				t.Fatalf("abandoned check refilled %d frames", len(bins))
			}
			r3sNoCancel(t, msgs)
			// The playback is retained (as across a reconnect) and must be
			// checked again before any refill, even within the interval.
			r.rec.set(false, nil)
			checks := r.rec.callCount()
			if got := r.s.RevalidateRecallPlayback(context.Background(), time.Hour); got != RecallPlaybackAllowed {
				t.Fatalf("revalidate after abandon = %s, want allowed (a fresh check)", got)
			}
			if r.rec.callCount() != checks+1 {
				t.Fatalf("no fresh check after abandon")
			}
			if _, more := r.s.DrainOutbound(); len(more) != 4 {
				t.Fatalf("fresh allow released %d frames, want 4 (seq 12..15)", len(more))
			}
		})
	}
}

// The timer and an affirmative result are both ready by the time the lock
// is free. The Recaller answers at offsets around the deadline, so the
// select takes the result in some iterations and the timer in others; either
// way the result is denied.
func TestVM12717R3Session_TimerAndLateResultBothReady(t *testing.T) {
	const timeout = 60 * time.Millisecond
	offsets := []time.Duration{-20 * time.Millisecond, -5 * time.Millisecond, 0, 5 * time.Millisecond, 20 * time.Millisecond}
	for i := 0; i < 2*len(offsets); i++ {
		answerAt := timeout + offsets[i%len(offsets)]
		r := newR1sRig(t, 40, "The designer said "+r1sBody)
		r.s.SetRecallPlaybackCheckTimeout(timeout)
		run, _ := r.s.BeginRecallPlaybackRevalidation(0)
		if run == nil {
			t.Fatalf("iteration %d: no check started", i)
		}
		if err := r.ack(t, 3); err != nil {
			t.Fatal(err)
		}
		r.s.DrainOutbound()
		r.rec.mu.Lock()
		r.rec.onCheck = func(int) { time.Sleep(answerAt) }
		r.rec.mu.Unlock()
		done := make(chan RecallPlaybackRevalidation, 1)
		r.s.mu.Lock()
		started := time.Now()
		go func() { done <- run(context.Background()) }()
		r3sSleepUntil(started.Add(3 * timeout))
		r.s.mu.Unlock()
		if got := r2sResult(t, done); got != RecallPlaybackInterrupted {
			t.Errorf("iteration %d (answer at %s): result = %s, want interrupted", i, answerAt, got)
			continue
		}
		msgs, bins := r.s.DrainOutbound()
		if len(bins) != 0 || len(r1sEnds(msgs)) != 1 {
			t.Errorf("iteration %d (answer at %s): frames=%d ends=%+v, want 0 frames and one cancel", i, answerAt, len(bins), r1sEnds(msgs))
		}
	}
}

// Brief lock contention well inside the deadline still lets an affirmative
// result release the held credit.
func TestVM12717R3Session_PositiveRecoveryAfterLockWait(t *testing.T) {
	r := newR1sRig(t, 40, "The designer said "+r1sBody)
	r.s.SetRecallPlaybackCheckTimeout(2 * time.Second)
	done, _ := r3sLockWait(t, r, context.Background())
	r.s.mu.Unlock()
	if got := r2sResult(t, done); got != RecallPlaybackAllowed {
		t.Fatalf("result = %s, want allowed", got)
	}
	msgs, bins := r.s.DrainOutbound()
	if len(bins) != 4 {
		t.Fatalf("released %d frames, want 4 (seq 12..15)", len(bins))
	}
	r3sNoCancel(t, msgs)
	r.clock.Advance(500 * time.Millisecond)
	if got := r.s.RevalidateRecallPlayback(context.Background(), time.Second); got != RecallPlaybackRecent {
		t.Fatalf("revalidate after allow = %s, want recent", got)
	}
}

// The user stops playback while the result waits for the lock past the
// deadline: the deadline denial is fenced off, so nothing is emitted for the
// stopped playback.
func TestVM12717R3Session_StopDuringLockWaitPastDeadline(t *testing.T) {
	r := newR1sRig(t, 40, "The designer said "+r1sBody)
	r.s.SetRecallPlaybackCheckTimeout(100 * time.Millisecond)
	done, started := r3sLockWait(t, r, context.Background())
	r.s.stopActivePlaybackLocked(stopPlaybackOptions{emitCancel: true, timelineDetail: "test_client_stop"})
	r3sSleepUntil(started.Add(200 * time.Millisecond))
	r.s.mu.Unlock()
	r.s.DrainOutbound() // the stop's own end
	if got := r2sResult(t, done); got != RecallPlaybackSuperseded {
		t.Fatalf("result = %s, want superseded", got)
	}
	if msgs, bins := r.s.DrainOutbound(); len(msgs) != 0 || len(bins) != 0 {
		t.Fatalf("result after stop emitted %d msgs (%+v), %d frames", len(msgs), msgs, len(bins))
	}
}

// A successor playback starts while the result waits for the lock past the
// deadline: the denial is fenced off and the successor refills normally.
func TestVM12717R3Session_SuccessorDuringLockWaitPastDeadline(t *testing.T) {
	r := newR1sRig(t, 40, "The designer said "+r1sBody)
	r.s.SetRecallPlaybackCheckTimeout(100 * time.Millisecond)
	done, started := r3sLockWait(t, r, context.Background())
	frames := make([][]byte, 30)
	for i := range frames {
		frames[i] = []byte{1, 0, 1, 0}
	}
	r.s.stopActivePlaybackLocked(stopPlaybackOptions{emitCancel: true, timelineDetail: "test_user_moved_on"})
	if err := r.s.beginPlaybackWithFramesLocked(PlaybackKindReceipt, nil, "Sent.", frames, captionCorrelation{UtteranceID: "u_next"}); err != nil {
		r.s.mu.Unlock()
		t.Fatal(err)
	}
	succ := r.s.activePlayback
	r3sSleepUntil(started.Add(200 * time.Millisecond))
	r.s.mu.Unlock()
	r.s.DrainOutbound()
	if got := r2sResult(t, done); got != RecallPlaybackSuperseded {
		t.Fatalf("result = %s, want superseded", got)
	}
	if msgs, bins := r.s.DrainOutbound(); len(msgs) != 0 || len(bins) != 0 {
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
}
