// Offline R1 rehearsal Session tests for ptone/scion#12717: in-progress cited
// recall playback is cancelled once on confirmed access loss.
// Compiled into pkg/voiceproto only via `go test -overlay`; never committed.
// They use the new RevalidateRecallPlayback API, so they are GREEN-only; the
// runtime RED proof is the hub/voice wire file.

package voiceproto

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// Spec literals asserted directly.
const (
	r1sAccessChangedText = "That source is no longer available to you."
	r1sBody              = "The rotation key is hunter-two and I rotate it at 3 pm."
	r1sLeak              = "hunter-two"
	r1sWindow            = 12 // DefaultCreditWindowFrames
	r1sFrameMs           = 20 // DefaultFrameDurationMs
)

type r1sClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *r1sClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *r1sClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// r1sRecaller is shaped like hub/voice.sessionRecaller: per-call sender check.
type r1sRecaller struct {
	mu       sync.Mutex
	facts    recall.Facts
	revoked  bool
	checkErr error
	calls    [][]recall.Fact
	onCheck  func(n int) // runs outside the lock, before the verdict
}

func (r *r1sRecaller) Read(context.Context, recall.Query) (recall.Facts, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.facts, nil
}

func (r *r1sRecaller) CheckAccess(_ context.Context, facts []recall.Fact) (bool, error) {
	r.mu.Lock()
	r.calls = append(r.calls, append([]recall.Fact(nil), facts...))
	n, hook := len(r.calls), r.onCheck
	r.mu.Unlock()
	if hook != nil {
		hook(n)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.checkErr != nil {
		return false, r.checkErr
	}
	return !r.revoked, nil
}

func (r *r1sRecaller) set(revoked bool, err error) {
	r.mu.Lock()
	r.revoked, r.checkErr = revoked, err
	r.mu.Unlock()
}

func (r *r1sRecaller) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func r1sFacts() recall.Facts {
	return recall.Facts{
		Status: recall.StatusOK,
		AsOf:   time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC),
		Facts: []recall.Fact{{
			Ref: "f1", Kind: recall.FactReply, Speaker: "designer", Project: "alpha",
			RecordedAt: time.Date(2026, 12, 29, 11, 0, 0, 0, time.UTC),
			QuotedText: r1sBody, Mentions: recall.ExtractMentions(r1sBody), Verified: true,
			MessageID: "msg-r1s", AgentID: "agent-designer",
		}},
		KnownNames: []string{"designer", "alpha"},
	}
}

type r1sRig struct {
	s     *Session
	rec   *r1sRecaller
	clock *r1sClock
	epoch uint64
	pb    PlaybackStartMessage
	msgs  []Message
	bins  int
}

// newR1sRig commits one recall turn whose verified answer cites msg-r1s and
// plays `frames` frames. The first credit window is already emitted.
func newR1sRig(t *testing.T, frames int, answer string) *r1sRig {
	t.Helper()
	clk := &r1sClock{now: time.Date(2026, 12, 29, 21, 0, 0, 0, time.UTC)}
	sim := NewSimProvider()
	sim.RegisterReadRoute("what did the designer say", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "designer", Limit: 3}}},
		Answer: func(recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: answer, FrameCount: frames}, nil
		},
	})
	disp := NewSimDispatcher([]DirectoryAgent{{AgentID: "designer", Project: "alpha", Allowed: true}})
	s := NewSession(sim, disp, SessionConfig{SessionID: "vs_r1s", FeedCorrelation: true, Clock: clk.Now})
	rec := &r1sRecaller{facts: r1sFacts()}
	s.SetRecall(rec, true)
	s.SetRecallTuning(0, time.Hour, 0)
	ready, err := s.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatal(err)
	}
	s.DrainOutbound()
	if err := s.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch, UtteranceID: "u_r1s",
		StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_r1s", "what did the designer say about the key"); err != nil {
		t.Fatal(err)
	}
	if err := s.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch, UtteranceID: "u_r1s",
		StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndRelease,
	}); err != nil {
		t.Fatal(err)
	}
	r := &r1sRig{s: s, rec: rec, clock: clk, epoch: ready.Epoch}
	msgs, bins := s.DrainOutbound()
	r.msgs, r.bins = msgs, len(bins)
	for _, m := range msgs {
		if st, ok := m.(PlaybackStartMessage); ok && st.Kind == PlaybackKindReceipt {
			r.pb = st
		}
	}
	srcs := answerSources(msgs)
	if r.pb.PlaybackID == "" || len(srcs) != 1 || srcs[0].State != AnswerSourceVerified {
		t.Fatalf("precondition: playback=%+v sources=%+v", r.pb, srcs)
	}
	want := frames
	if want > r1sWindow {
		want = r1sWindow
	}
	if r.bins != want {
		t.Fatalf("precondition: first window frames = %d, want %d", r.bins, want)
	}
	if got := rec.callCount(); got != 1 {
		t.Fatalf("precondition: pre-emit CheckAccess calls = %d, want 1", got)
	}
	return r
}

func (r *r1sRig) ack(t *testing.T, seq int64) error {
	t.Helper()
	return r.s.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: r.epoch,
		PlaybackID: r.pb.PlaybackID, Generation: r.pb.Generation, Seq: seq, Status: PlaybackAckProgress,
	})
}

func r1sEnds(msgs []Message) (out []PlaybackEndMessage) {
	for _, m := range msgs {
		if e, ok := m.(PlaybackEndMessage); ok {
			out = append(out, e)
		}
	}
	return
}

func r1sErrors(msgs []Message) (out []SessionErrorMessage) {
	for _, m := range msgs {
		if e, ok := m.(SessionErrorMessage); ok {
			out = append(out, e)
		}
	}
	return
}

func r1sQuoteSpan(t *testing.T, msgs []Message) string {
	t.Helper()
	for _, m := range msgs {
		if c, ok := m.(CaptionUpdateMessage); ok && strings.Contains(c.Text, r1sLeak) {
			return c.SpanID
		}
	}
	t.Fatalf("no quote caption")
	return ""
}

func TestVM12717R1Session_BindsCitedRecallPlaybackOnly(t *testing.T) {
	r := newR1sRig(t, 20, "The designer said "+r1sBody)
	if got := r.s.RevalidateRecallPlayback(context.Background(), 0); got != RecallPlaybackAllowed {
		t.Fatalf("revalidate = %s, want allowed", got)
	}
	r.rec.mu.Lock()
	last := r.rec.calls[len(r.rec.calls)-1]
	r.rec.mu.Unlock()
	if len(last) != 1 || last[0].MessageID != "msg-r1s" || last[0].AgentID != "agent-designer" {
		t.Fatalf("revalidation cited %+v, want msg-r1s/agent-designer", last)
	}
	// The receipt is not a grouped recap: recap sender set stays recap-only.
	if ids := r.s.ActiveRecapSenderAgentIDs(); len(ids) != 0 {
		t.Fatalf("recap senders = %q, want none for a recall receipt", ids)
	}
	msgs, _ := r.s.DrainOutbound()
	if len(r1sEnds(msgs)) != 0 || len(msgs) != 0 {
		t.Fatalf("allowed revalidation emitted %+v", msgs)
	}
}

func TestVM12717R1Session_UnrelatedPlaybacksNeverChecked(t *testing.T) {
	r := newR1sRig(t, 20, "The designer said "+r1sBody)
	before := r.rec.callCount()
	frames := make([][]byte, 20)
	for i := range frames {
		frames[i] = []byte{1, 0, 1, 0}
	}
	cases := []struct {
		name string
		kind PlaybackKind
		ids  []string
	}{
		{"plain_receipt", PlaybackKindReceipt, nil},
		{"clarification", PlaybackKindClarification, nil},
		{"grouped_recap", PlaybackKindCatchupRecap, []string{"m1"}},
	}
	for _, tc := range cases {
		r.s.mu.Lock()
		r.s.stopActivePlaybackLocked(stopPlaybackOptions{timelineDetail: "test_replace"})
		err := r.s.beginPlaybackWithFramesLocked(tc.kind, tc.ids, "unrelated text", frames, captionCorrelation{UtteranceID: "u_other"})
		r.s.mu.Unlock()
		if err != nil {
			t.Fatalf("%s: begin: %v", tc.name, err)
		}
		r.rec.set(true, nil) // even a revoked sender must not affect it
		if got := r.s.RevalidateRecallPlayback(context.Background(), 0); got != RecallPlaybackNotApplicable {
			t.Fatalf("%s: revalidate = %s, want not_applicable", tc.name, got)
		}
	}
	if got := r.rec.callCount(); got != before {
		t.Fatalf("unrelated playbacks made %d access checks, want 0", got-before)
	}
	msgs, _ := r.s.DrainOutbound()
	for _, e := range r1sEnds(msgs) {
		if e.Reason == PlaybackEndCancelled {
			t.Fatalf("unrelated playback cancelled: %+v", e)
		}
	}
}

func TestVM12717R1Session_UncitedRecallAnswerNotBound(t *testing.T) {
	r := newR1sRig(t, 20, "The designer said "+r1sBody)
	r.s.mu.Lock()
	r.s.stopActivePlaybackLocked(stopPlaybackOptions{timelineDetail: "test_replace"})
	frames := [][]byte{{1, 0}, {1, 0}}
	_ = r.s.beginPlaybackWithFramesLocked(PlaybackKindReceipt, nil, "I couldn't find that.", frames, captionCorrelation{UtteranceID: "u_x"})
	r.s.bindRecallPlaybackAccessLocked(recallOutcome{state: AnswerSourceUnavailable, text: "I couldn't find that."}, "u_x", "req_x")
	r.s.bindRecallPlaybackAccessLocked(recallOutcome{state: AnswerSourceVerified, inbox: &recall.InboxSummary{}, cites: r1sFacts().Facts}, "u_x", "req_x")
	bound := r.s.activePlayback.RecallAccess != nil
	r.s.mu.Unlock()
	if bound {
		t.Fatalf("uncited or Inbox outcome bound recall access")
	}
}

func TestVM12717R1Session_LossCancelsOnceAndWithdraws(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{{"denied", nil}, {"check_error_fails_closed", errors.New("store down")}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newR1sRig(t, 20, "The designer said "+r1sBody)
			span := r1sQuoteSpan(t, r.msgs)
			if len(r.s.FocusedAnswerSources()) == 0 {
				t.Fatalf("precondition: answer should focus its source")
			}
			if tc.err != nil {
				r.rec.set(false, tc.err)
			} else {
				r.rec.set(true, nil)
			}
			if got := r.s.RevalidateRecallPlayback(context.Background(), 0); got != RecallPlaybackInterrupted {
				t.Fatalf("revalidate = %s, want interrupted", got)
			}
			msgs, bins := r.s.DrainOutbound()
			ends := r1sEnds(msgs)
			if len(ends) != 1 || ends[0].Reason != PlaybackEndCancelled || ends[0].PlaybackID != r.pb.PlaybackID || ends[0].Generation != r.pb.Generation {
				t.Fatalf("ends = %+v, want one cancelled for %s", ends, r.pb.PlaybackID)
			}
			if len(bins) != 0 {
				t.Fatalf("%d frames emitted on interrupt", len(bins))
			}
			caps := assistantCaptions(msgs)
			var replaced bool
			for _, m := range msgs {
				if c, ok := m.(CaptionUpdateMessage); ok && c.SpanID == span && c.Text == r1sAccessChangedText && c.Final {
					replaced = true
				}
			}
			if !replaced || len(caps) != 1 {
				t.Fatalf("captions = %q, want only the replacement on span %s", caps, span)
			}
			srcs := answerSources(msgs)
			if len(srcs) != 1 || srcs[0].State != AnswerSourceAccessChanged || len(srcs[0].Sources) != 0 || srcs[0].UtteranceID != "u_r1s" || srcs[0].RequestID != "req_r1s" {
				t.Fatalf("answer.source = %+v, want access_changed without sources for u_r1s", srcs)
			}
			for _, m := range msgs {
				raw, _ := MarshalMessage(m)
				for _, leak := range []string{r1sLeak, "msg-r1s", "agent-designer"} {
					if strings.Contains(string(raw), leak) {
						t.Fatalf("stale detail %q after loss: %s", leak, raw)
					}
				}
			}
			if f := r.s.FocusedAnswerSources(); len(f) != 0 {
				t.Fatalf("focus not cleared: %+v", f)
			}
			for _, va := range r.s.VisibleAnswers() {
				if strings.Contains(va.Text, r1sLeak) {
					t.Fatalf("visible answer still holds the quote: %+v", va)
				}
			}
			// Cancel once: further checks find nothing to cancel.
			if got := r.s.RevalidateRecallPlayback(context.Background(), 0); got != RecallPlaybackNotApplicable {
				t.Fatalf("second revalidate = %s, want not_applicable", got)
			}
			// Late acks for the cancelled playback are consumed quietly.
			for _, seq := range []int64{0, 11} {
				if err := r.ack(t, seq); err != nil {
					t.Fatalf("late ack seq %d: %v", seq, err)
				}
			}
			late, lateBins := r.s.DrainOutbound()
			if len(late) != 0 || len(lateBins) != 0 {
				t.Fatalf("late acks produced %d msgs (%+v) and %d frames", len(late), r1sErrors(late), len(lateBins))
			}
		})
	}
}

func TestVM12717R1Session_SuccessorPlaybackUntouched(t *testing.T) {
	r := newR1sRig(t, 20, "The designer said "+r1sBody)
	var successor string
	r.rec.onCheck = func(n int) {
		if n != 2 {
			return
		}
		// While the check is outstanding, the user moves on: the recall
		// playback ends and an unrelated receipt starts.
		r.s.mu.Lock()
		r.s.stopActivePlaybackLocked(stopPlaybackOptions{emitCancel: true, timelineDetail: "test_user_moved_on"})
		_ = r.s.beginPlaybackWithFramesLocked(PlaybackKindReceipt, nil, "Sent.", [][]byte{{1, 0}, {1, 0}}, captionCorrelation{UtteranceID: "u_next"})
		successor = r.s.activePlayback.PlaybackID
		r.s.mu.Unlock()
	}
	r.rec.set(true, nil)
	if got := r.s.RevalidateRecallPlayback(context.Background(), 0); got != RecallPlaybackSuperseded {
		t.Fatalf("revalidate = %s, want superseded", got)
	}
	msgs, _ := r.s.DrainOutbound()
	var cancelled []PlaybackEndMessage
	for _, e := range r1sEnds(msgs) {
		if e.Reason == PlaybackEndCancelled {
			cancelled = append(cancelled, e)
		}
	}
	if len(cancelled) != 1 || cancelled[0].PlaybackID != r.pb.PlaybackID {
		t.Fatalf("cancelled ends = %+v, want only the user's own stop of %s", cancelled, r.pb.PlaybackID)
	}
	for _, c := range assistantCaptions(msgs) {
		if c == r1sAccessChangedText {
			t.Fatalf("superseded loss replaced a caption")
		}
	}
	if s := answerSources(msgs); len(s) != 0 {
		t.Fatalf("superseded loss emitted answer.source %+v", s)
	}
	r.s.mu.Lock()
	active := r.s.activePlayback
	r.s.mu.Unlock()
	if active == nil || active.PlaybackID != successor {
		t.Fatalf("successor playback %s was disturbed: active=%+v", successor, active)
	}
	// A successor ack is not mistaken for a late ack of the old playback.
	err := r.s.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: r.epoch,
		PlaybackID: active.PlaybackID, Generation: active.Generation, Seq: 0, Status: PlaybackAckProgress,
	})
	if err != nil {
		t.Fatalf("successor ack: %v", err)
	}
}

func TestVM12717R1Session_StaleEpochFenceIsNoop(t *testing.T) {
	r := newR1sRig(t, 20, "The designer said "+r1sBody)
	r.s.mu.Lock()
	pb := r.s.activePlayback
	stale := recallPlaybackFence{epoch: r.s.epoch + 1, playbackID: pb.PlaybackID, generation: pb.Generation}
	staleGen := recallPlaybackFence{epoch: r.s.epoch, playbackID: pb.PlaybackID, generation: pb.Generation + 1}
	a := r.s.interruptRecallPlaybackLocked(stale)
	b := r.s.interruptRecallPlaybackLocked(staleGen)
	still := r.s.activePlayback == pb
	r.s.mu.Unlock()
	if a || b || !still {
		t.Fatalf("stale fence cancelled playback: epoch=%v gen=%v still=%v", a, b, still)
	}
}

func TestVM12717R1Session_ConcurrentTickerAndAckCancelOnce(t *testing.T) {
	r := newR1sRig(t, 20, "The designer said "+r1sBody)
	r.rec.set(true, nil)
	var wg sync.WaitGroup
	results := make(chan RecallPlaybackRevalidation, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- r.s.RevalidateRecallPlayback(context.Background(), 0)
		}()
	}
	wg.Wait()
	close(results)
	interrupted := 0
	for res := range results {
		if res == RecallPlaybackInterrupted {
			interrupted++
		}
	}
	msgs, _ := r.s.DrainOutbound()
	if interrupted != 1 || len(r1sEnds(msgs)) != 1 || len(answerSources(msgs)) != 1 {
		t.Fatalf("interrupted=%d ends=%d sources=%d, want exactly one cancel", interrupted, len(r1sEnds(msgs)), len(answerSources(msgs)))
	}
}

// r1sResidual simulates a client rendering one 20 ms frame per tick and
// acking it, with the handler's ack-path revalidation (minInterval) before
// each ack, and an optional ticker-equivalent check every tickerEvery.
// Access is lost lossAfter into playback. It returns the frames sent after
// loss and the playback time from loss to cancel.
func r1sResidual(t *testing.T, frames int, minInterval, lossAfter time.Duration) (after int, lossToCancel time.Duration, checks int) {
	t.Helper()
	r := newR1sRig(t, frames, "The designer said "+r1sBody)
	start := r.clock.Now()
	lost := false
	checksBefore := r.rec.callCount()
	for seq := int64(0); seq < int64(frames); seq++ {
		r.clock.Advance(r1sFrameMs * time.Millisecond)
		if !lost && r.clock.Now().Sub(start) >= lossAfter {
			r.rec.set(true, nil)
			lost = true
		}
		res := r.s.RevalidateRecallPlayback(context.Background(), minInterval)
		if err := r.ack(t, seq); err != nil {
			t.Fatalf("ack %d: %v", seq, err)
		}
		_, bins := r.s.DrainOutbound()
		if res == RecallPlaybackInterrupted {
			if len(bins) != 0 {
				t.Fatalf("frames after cancel: %d", len(bins))
			}
			return after, r.clock.Now().Sub(start) - lossAfter, r.rec.callCount() - checksBefore
		}
		if lost {
			after += len(bins)
		}
	}
	return after, -1, r.rec.callCount() - checksBefore
}

func TestVM12717R1Session_ResidualWindow(t *testing.T) {
	cases := []struct {
		name        string
		frames      int
		minInterval time.Duration
		lossAfter   time.Duration
		// Independent bound: one interval of 1-frame-per-tick refill.
		maxAfter int
	}{
		// Default 1 s ack revalidation, loss just after start (worst case
		// is loss right after a check: a full interval of refill).
		{"ack_1s_loss_at_20ms", 400, time.Second, 20 * time.Millisecond, 1000 / r1sFrameMs},
		{"ack_1s_loss_at_1020ms", 400, time.Second, 1020 * time.Millisecond, 1000 / r1sFrameMs},
		{"ack_1s_loss_at_1500ms", 400, time.Second, 1500 * time.Millisecond, 1000 / r1sFrameMs},
		// The 15 s ticker alone (what a ticker-only fix leaves).
		{"ticker_15s_only_loss_at_20ms", 1000, 15 * time.Second, 20 * time.Millisecond, 15000 / r1sFrameMs},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			after, l2c, checks := r1sResidual(t, tc.frames, tc.minInterval, tc.lossAfter)
			t.Logf("OBSERVED %s frames_after_loss=%d audio_after_loss_ms=%d loss_to_cancel=%s access_checks_during_playback=%d",
				tc.name, after, after*r1sFrameMs, l2c, checks)
			if l2c < 0 {
				t.Fatalf("never cancelled")
			}
			if after > tc.maxAfter {
				t.Fatalf("frames after loss %d > bound %d", after, tc.maxAfter)
			}
			if l2c > tc.minInterval {
				t.Fatalf("loss to cancel %s > interval %s", l2c, tc.minInterval)
			}
		})
	}
}

func TestVM12717R1Session_BoundedChecksNoLoss(t *testing.T) {
	const frames = 250 // 5 s of audio
	r := newR1sRig(t, frames, "The designer said "+r1sBody)
	before := r.rec.callCount()
	for seq := int64(0); seq < frames; seq++ {
		r.clock.Advance(r1sFrameMs * time.Millisecond)
		if res := r.s.RevalidateRecallPlayback(context.Background(), time.Second); res == RecallPlaybackInterrupted {
			t.Fatalf("control interrupted")
		}
		if err := r.ack(t, seq); err != nil {
			t.Fatalf("ack %d: %v", seq, err)
		}
		r.s.DrainOutbound()
	}
	checks := r.rec.callCount() - before
	t.Logf("OBSERVED bounded acks=%d access_checks=%d (5 s playback, 1 s interval)", frames, checks)
	if checks > 5 || checks < 4 {
		t.Fatalf("access checks = %d over 5 s at 1 s spacing, want 4..5 (not one per ack)", checks)
	}
}
