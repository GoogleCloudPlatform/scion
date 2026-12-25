package voiceproto

import (
	"context"
	"testing"
	"time"
)

const idleGraceTestTimeout = 30 * time.Second

func deliverIdleGraceReply(t *testing.T, sess *Session, id string, frames int) {
	t.Helper()
	if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: id, Sender: "build-red", Project: "red", Summary: "Synthetic update", FrameCount: frames,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
}

func idleGracePlaying(sess *Session) bool {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return sess.activePlayback != nil
}

func hasIdleClose(sess *Session) bool {
	for _, m := range sess.OutboundMessages() {
		if cm, ok := m.(SessionCloseMessage); ok && cm.Code == CloseCodeIdleTimeout {
			return true
		}
	}
	return false
}

func completeLastPlayback(t *testing.T, sess *Session, epoch uint64) {
	t.Helper()
	pb := lastPlaybackStart(t, sess.OutboundMessages())
	if err := sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
		PlaybackID: pb.PlaybackID, Generation: pb.Generation, Seq: int64(pb.TotalFrames - 1), Status: PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("complete ack: %v", err)
	}
}

func TestIdleGrace_JustStartedPlaybackFinishesThenIdleCloses(t *testing.T) {
	clk := newFakeClock()
	sess, _, _, epoch := newConnectedSimSession(t, clk)

	clk.Advance(idleGraceTestTimeout - 10*time.Millisecond)
	deliverIdleGraceReply(t, sess, "msg_grace", 6)
	if !idleGracePlaying(sess) {
		t.Fatal("expected active playback")
	}

	// Past the idle deadline but inside the grace bound: playback survives.
	clk.Advance(time.Second)
	if sess.CheckIdleTimeout() {
		t.Fatal("idle timeout cut off just-started playback inside the grace bound")
	}
	completeLastPlayback(t, sess, epoch)
	if idleGracePlaying(sess) {
		t.Fatal("playback should have completed")
	}
	if ids := sess.PendingReplyIDs(); len(ids) != 0 {
		t.Fatalf("completed reply still pending: %v", ids)
	}

	// The session then closes as idle.
	clk.Advance(idleGraceTestTimeout)
	if !sess.CheckIdleTimeout() {
		t.Fatal("session should close as idle once playback is done")
	}
	if !hasIdleClose(sess) {
		t.Fatal("expected session.close(idle_timeout)")
	}
}

func TestIdleGrace_LongPlaybackEndsAtBound(t *testing.T) {
	clk := newFakeClock()
	sess, _, disp, _ := newConnectedSimSession(t, clk)

	clk.Advance(idleGraceTestTimeout - 10*time.Millisecond)
	deliverIdleGraceReply(t, sess, "msg_long", 90)

	bound := time.Duration(IdlePlaybackGraceMs) * time.Millisecond
	clk.Advance(bound - time.Millisecond)
	if sess.CheckIdleTimeout() {
		t.Fatal("session closed before the grace bound")
	}
	clk.Advance(time.Millisecond)
	if !sess.CheckIdleTimeout() {
		t.Fatal("session should end at the grace bound")
	}
	if idleGracePlaying(sess) {
		t.Fatal("playback must stop when the session closes")
	}
	if ids := sess.PendingReplyIDs(); len(ids) != 1 || ids[0] != "msg_long" {
		t.Fatalf("interrupted reply must stay pending, got %v", ids)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatal("unexpected dispatch")
	}
}

func TestIdleGrace_ReplyArrivingAtExpiryStaysPendingAndPlaysOnce(t *testing.T) {
	clk := newFakeClock()
	sess, _, _, _ := newConnectedSimSession(t, clk)

	clk.Advance(idleGraceTestTimeout)
	framesBefore := len(sess.OutboundFrames())
	deliverIdleGraceReply(t, sess, "msg_expiring", 6)

	if idleGracePlaying(sess) {
		t.Fatal("reply must not be presented on the expiring session")
	}
	if len(sess.OutboundFrames()) != framesBefore {
		t.Fatal("no audio may be emitted on the expiring session")
	}
	if ids := sess.PendingReplyIDs(); len(ids) != 1 || ids[0] != "msg_expiring" {
		t.Fatalf("reply must stay pending, got %v", ids)
	}
	if !sess.CheckIdleTimeout() {
		t.Fatal("expired session should close as idle")
	}
	if ids := sess.PendingReplyIDs(); len(ids) != 1 {
		t.Fatalf("reply lost across close: %v", ids)
	}

	// Authorized reconnect: the reply is offered again (card, no automatic
	// replay) and plays exactly once when selected.
	sess.BeginTransportConnect()
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
		Audio: DefaultAudioFormat(), RequestedCreditWindow: DefaultCreditWindowFrames,
	})
	if err != nil {
		t.Fatalf("reconnect hello: %v", err)
	}
	if ids := sess.PendingReplyIDs(); len(ids) != 1 || ids[0] != "msg_expiring" {
		t.Fatalf("reply must be pending after reconnect, got %v", ids)
	}
	countReplyStarts := func() int {
		n := 0
		for _, m := range sess.OutboundMessages() {
			if ps, ok := m.(PlaybackStartMessage); ok && ps.Kind == PlaybackKindReply {
				n++
			}
		}
		return n
	}
	if countReplyStarts() != 0 {
		t.Fatal("reply must not auto-play before selection")
	}
	// Redelivery of the same message must not duplicate it.
	deliverIdleGraceReply(t, sess, "msg_expiring", 6)
	if countReplyStarts() != 0 || len(sess.PendingReplyIDs()) != 1 {
		t.Fatal("redelivery must be idempotent")
	}
	if err := sess.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: ready.Epoch,
		MessageID: "msg_expiring", Action: CardActionSelected,
	}); err != nil {
		t.Fatalf("select card: %v", err)
	}
	if got := countReplyStarts(); got != 1 {
		t.Fatalf("reply played %d times after selection, want 1", got)
	}
}
