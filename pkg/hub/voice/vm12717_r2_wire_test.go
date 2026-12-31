// Offline R2 rehearsal wire tests for ptone/scion#12717: a slow recall
// playback re-authorization check through the real hub/voice handler.
// Compiled into pkg/hub/voice only via `go test -overlay`, together with the
// R1 wire test file whose connection helpers they reuse; never committed.

package voice

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// r2wSlow is a CheckReplyAccess double whose calls after arm() block until
// release() (or the test ends), then return allowed.
type r2wSlow struct {
	mu       sync.Mutex
	armed    bool
	revoked  bool
	gate     chan struct{}
	entered  chan struct{}
	enterOne sync.Once
	calls    int
}

func newR2wSlow(t *testing.T) *r2wSlow {
	s := &r2wSlow{gate: make(chan struct{}), entered: make(chan struct{})}
	t.Cleanup(s.release)
	return s
}

func (s *r2wSlow) access(string) bool {
	s.mu.Lock()
	s.calls++
	armed, gate := s.armed, s.gate
	s.mu.Unlock()
	if armed {
		s.enterOne.Do(func() { close(s.entered) })
		<-gate
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.revoked
}

func (s *r2wSlow) arm(revoked bool) {
	s.mu.Lock()
	s.armed, s.revoked = true, revoked
	s.mu.Unlock()
}

func (s *r2wSlow) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.gate:
	default:
		close(s.gate)
	}
}

func (s *r2wSlow) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-s.entered:
	case <-time.After(3 * time.Second):
		t.Fatalf("access check never started")
	}
}

func r2wStart(t *testing.T, access func(string) bool, frames int, checkTimeout time.Duration) *r1wConn {
	t.Helper()
	deps := newFakeDeps()
	deps.recallOn = true
	deps.replyAccess = access
	deps.readRecall = func(context.Context, AuthSnapshot, recall.Query) (recall.Facts, error) {
		return r1wFacts(), nil
	}
	prov := voiceproto.NewSimProvider()
	prov.RegisterReadRoute(DefaultSimPrompt, voiceproto.ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "designer", Limit: 3}}},
		Answer: func(recall.Facts) (voiceproto.SpokenResponse, error) {
			return voiceproto.SpokenResponse{Text: "The designer said The rotation key is hunter-two and I rotate it at 3 pm.", FrameCount: frames}, nil
		},
	})
	disp := voiceproto.NewSimDispatcher([]voiceproto.DirectoryAgent{{AgentID: "designer", Project: "alpha", Allowed: true}})
	cfg := DefaultConfig()
	cfg.RecheckInterval = 15 * time.Second
	cfg.RecallPlaybackCheckTimeout = checkTimeout
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(prov, disp, sc)
	}
	ts, _ := startTestServer(t, deps, cfg)
	d := websocket.Dialer{Subprotocols: []string{SubprotocolV1Recall, SubprotocolV1}}
	conn, _, err := d.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
	})
	ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
	c := &r1wConn{t: t, conn: conn, epoch: ready.Epoch}
	c.startReader()
	writeControl(t, conn, voiceproto.InputStartMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "u_r1w", StreamID: 1, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
	})
	writeControl(t, conn, voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: "u_r1w", StreamID: 1, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
	})
	c.pump(3*time.Second, func() bool { return c.start != nil && c.bin >= r1wCreditWindow })
	if c.start == nil || c.bin != r1wCreditWindow || c.lastSrcState() != voiceproto.AnswerSourceVerified {
		t.Fatalf("precondition: start=%v frames=%d state=%s", c.start != nil, c.bin, c.lastSrcState())
	}
	return c
}

// A check that never finishes is bounded by RecallPlaybackCheckTimeout and
// fails closed: no refill for the ack that started it, one cancel.
func TestVM12717R2Wire_SlowCheckTimeoutFailsClosed(t *testing.T) {
	slow := newR2wSlow(t)
	c := r2wStart(t, slow.access, 40, 200*time.Millisecond)
	time.Sleep(1100 * time.Millisecond) // > default 1 s revalidation interval
	slow.arm(false)                     // would allow, but never in time
	c.loss = true
	ackAt := time.Now()
	c.ack(int64(c.bin - 1))
	slow.waitEntered(t)
	after := c.pump(2*time.Second, func() bool { return c.cancels() > 0 })
	cancelAfter := time.Since(ackAt).Round(time.Millisecond)
	// The replacement caption and answer.source follow playback.end.
	after += c.pump(200*time.Millisecond, nil)
	t.Logf("OBSERVED timeout frames_after_ack=%d cancels=%d ack_to_cancel=%s timeout=200ms", after, c.cancels(), cancelAfter)
	if after != 0 {
		t.Fatalf("frames after the ack whose check timed out = %d, want 0", after)
	}
	if c.cancels() != 1 {
		t.Fatalf("cancels = %d, want 1", c.cancels())
	}
	if cancelAfter > time.Second {
		t.Fatalf("timeout cancel took %s, want about 200ms", cancelAfter)
	}
	c.assertWithdrawn(t)
	slow.release()
	c.ack(int64(c.bin - 1)) // late ack: consumed quietly
	if n := c.pump(200*time.Millisecond, nil); n != 0 || len(c.errs) != 0 {
		t.Fatalf("after late positive and late ack: frames=%d errs=%+v", n, c.errs)
	}
}

// A slow positive check holds the refill until it completes, then releases
// it: nothing is lost and playback continues.
func TestVM12717R2Wire_SlowPositiveHoldsThenRefills(t *testing.T) {
	slow := newR2wSlow(t)
	c := r2wStart(t, slow.access, 40, 5*time.Second)
	time.Sleep(1100 * time.Millisecond)
	slow.arm(false)
	c.ack(int64(c.bin - 1))
	slow.waitEntered(t)
	held := c.pump(300*time.Millisecond, nil)
	slow.release()
	released := c.pump(time.Second, func() bool { return c.bin >= 2*r1wCreditWindow })
	t.Logf("OBSERVED slow_positive frames_while_pending=%d frames_after_allow=%d total=%d cancels=%d errs=%d",
		held, released, c.bin, c.cancels(), len(c.errs))
	if held != 0 {
		t.Fatalf("refilled %d frames while the check was pending", held)
	}
	if released != r1wCreditWindow {
		t.Fatalf("released %d frames after allow, want %d", released, r1wCreditWindow)
	}
	for i := 0; i < 5 && c.bin < 40; i++ {
		c.ack(int64(c.bin - 1))
		c.pump(200*time.Millisecond, func() bool { return c.bin >= 40 })
	}
	if c.bin != 40 || c.cancels() != 0 || len(c.errs) != 0 {
		t.Fatalf("slow positive control: total=%d cancels=%d errs=%+v", c.bin, c.cancels(), c.errs)
	}
}

// Stop stays responsive while a slow check is pending: the client's
// interrupted ack is processed at once, so the check's later positive result
// releases nothing for the stopped playback.
func TestVM12717R2Wire_StopResponsiveDuringSlowCheck(t *testing.T) {
	slow := newR2wSlow(t)
	c := r2wStart(t, slow.access, 40, 5*time.Second)
	time.Sleep(1100 * time.Millisecond)
	slow.arm(false)
	c.ack(int64(c.bin - 1))
	slow.waitEntered(t)
	writeControl(t, c.conn, voiceproto.PlaybackAckMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck, Epoch: c.epoch,
		PlaybackID: c.start.PlaybackID, Generation: c.start.Generation,
		Seq: int64(c.bin - 1), Status: voiceproto.PlaybackAckInterrupted,
	})
	c.pump(200*time.Millisecond, nil)
	slow.release()
	after := c.pump(500*time.Millisecond, nil)
	t.Logf("OBSERVED stop_during_slow_check frames_after_release=%d cancels=%d captions=%d errs=%d", after, c.cancels(), len(c.caps), len(c.errs))
	if after != 0 {
		t.Fatalf("%d frames released for a stopped playback", after)
	}
	for _, cp := range c.caps {
		if cp.text == r1wAccessChangedText {
			t.Fatalf("positive check after stop replaced the caption")
		}
	}
	if len(c.errs) != 0 {
		t.Fatalf("unexpected session.error: %+v", c.errs)
	}
}
