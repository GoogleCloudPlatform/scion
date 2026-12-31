// Offline R1 rehearsal wire tests for ptone/scion#12717: sender access lost
// while a cited recall answer is already playing, through the real hub/voice
// WebSocket handler, real recheck ticker and real sessionRecaller.
// Compiled into pkg/hub/voice only via `go test -overlay`; never committed.
//
// These tests use only API that exists before the fix, so they compile on the
// baseline and fail there at runtime.

package voice

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// Spec literals asserted directly (not production constants).
const (
	r1wAccessChangedText = "That source is no longer available to you."
	r1wBodyLeak          = "hunter-two"
	r1wCreditWindow      = 12 // voiceproto.DefaultCreditWindowFrames
)

type r1wProbe struct {
	mu          sync.Mutex
	revoked     bool
	accessCalls int
	mark        int
}

func (p *r1wProbe) access(string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.accessCalls++
	return !p.revoked
}

func (p *r1wProbe) revoke() {
	p.mu.Lock()
	p.revoked = true
	p.mark = p.accessCalls
	p.mu.Unlock()
}

func (p *r1wProbe) callsSinceMark() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.accessCalls - p.mark
}

type r1wCaption struct {
	span, text  string
	interrupted bool
}

type r1wConn struct {
	t        *testing.T
	conn     *websocket.Conn
	epoch    uint64
	start    *voiceproto.PlaybackStartMessage
	srcs     []voiceproto.AnswerSourceMessage
	caps     []r1wCaption
	ends     []voiceproto.PlaybackEndMessage
	errs     []voiceproto.SessionErrorMessage
	bin      int
	afterEnd int // binary frames for the receipt after its playback.end
	rawAfter []string
	loss     bool
	evts     chan r1wEvt
}

type r1wEvt struct {
	mt   int
	data []byte
}

func (c *r1wConn) startReader() {
	c.evts = make(chan r1wEvt, 1024)
	go func() {
		defer close(c.evts)
		for {
			mt, data, err := c.conn.ReadMessage()
			if err != nil {
				return
			}
			c.evts <- r1wEvt{mt: mt, data: data}
		}
	}()
}

func (c *r1wConn) pump(d time.Duration, stop func() bool) int {
	got := 0
	timer := time.NewTimer(d)
	defer timer.Stop()
	for stop == nil || !stop() {
		var ev r1wEvt
		var ok bool
		select {
		case ev, ok = <-c.evts:
			if !ok {
				c.t.Fatalf("websocket closed during test")
			}
		case <-timer.C:
			return got
		}
		if ev.mt == websocket.BinaryMessage {
			got++
			c.bin++
			if c.cancels() > 0 {
				c.afterEnd++
			}
			continue
		}
		if c.loss {
			c.rawAfter = append(c.rawAfter, string(ev.data))
		}
		msg, err := voiceproto.UnmarshalMessage(ev.data)
		if err != nil {
			continue
		}
		switch v := msg.(type) {
		case voiceproto.PlaybackStartMessage:
			if v.Kind == voiceproto.PlaybackKindReceipt {
				vv := v
				c.start = &vv
			}
		case voiceproto.AnswerSourceMessage:
			c.srcs = append(c.srcs, v)
		case voiceproto.CaptionUpdateMessage:
			if v.Speaker == voiceproto.CaptionSpeakerAssistant {
				c.caps = append(c.caps, r1wCaption{span: v.SpanID, text: v.Text, interrupted: v.Interrupted})
			}
		case voiceproto.PlaybackEndMessage:
			c.ends = append(c.ends, v)
		case voiceproto.SessionErrorMessage:
			c.errs = append(c.errs, v)
		}
	}
	return got
}

func (c *r1wConn) cancels() int {
	n := 0
	for _, e := range c.ends {
		if e.Reason == voiceproto.PlaybackEndCancelled {
			n++
		}
	}
	return n
}

func (c *r1wConn) lastSrcState() voiceproto.AnswerSourceState {
	if len(c.srcs) == 0 {
		return ""
	}
	return c.srcs[len(c.srcs)-1].State
}

func (c *r1wConn) ack(seq int64) {
	writeControl(c.t, c.conn, voiceproto.PlaybackAckMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck, Epoch: c.epoch,
		PlaybackID: c.start.PlaybackID, Generation: c.start.Generation,
		Seq: seq, Status: voiceproto.PlaybackAckProgress,
	})
}

func r1wFacts() recall.Facts {
	body := "The rotation key is hunter-two and I rotate it at 3 pm."
	return recall.Facts{
		Status: recall.StatusOK,
		AsOf:   time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC),
		Facts: []recall.Fact{{
			Ref: "f1", Kind: recall.FactReply, Speaker: "designer", Project: "alpha",
			RecordedAt: time.Date(2026, 12, 29, 11, 0, 0, 0, time.UTC),
			QuotedText: body, Mentions: recall.ExtractMentions(body), Verified: true,
			MessageID: "msg-r1w", AgentID: "agent-designer",
		}},
		KnownNames: []string{"designer", "alpha"},
	}
}

func r1wStart(t *testing.T, p *r1wProbe, frames int, recheck time.Duration) *r1wConn {
	return r1wStartWindow(t, p, frames, recheck, 0)
}

// r1wStartWindow requests a credit window (0 = Hub default of 12).
func r1wStartWindow(t *testing.T, p *r1wProbe, frames int, recheck time.Duration, window int) *r1wConn {
	t.Helper()
	deps := newFakeDeps()
	deps.recallOn = true
	deps.replyAccess = p.access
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
	cfg.RecheckInterval = recheck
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
		RequestedCreditWindow: window,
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
	want := r1wCreditWindow
	if window > 0 {
		want = window
	}
	c.pump(3*time.Second, func() bool { return c.start != nil && c.bin >= want })
	if c.start == nil || c.bin != want || c.lastSrcState() != voiceproto.AnswerSourceVerified {
		t.Fatalf("precondition: start=%v frames=%d state=%s", c.start != nil, c.bin, c.lastSrcState())
	}
	return c
}

// assertWithdrawn checks the access-loss presentation: one cancel for the
// receipt, the quote caption span replaced, sources withdrawn, no body text
// after loss, and no session.error.
func (c *r1wConn) assertWithdrawn(t *testing.T) {
	t.Helper()
	if c.cancels() != 1 || c.ends[0].PlaybackID != c.start.PlaybackID || c.ends[0].Generation != c.start.Generation {
		t.Fatalf("want exactly 1 playback.end(cancelled) for %s/%d, got %+v", c.start.PlaybackID, c.start.Generation, c.ends)
	}
	if c.afterEnd != 0 {
		t.Fatalf("%d frames after playback.end(cancelled)", c.afterEnd)
	}
	quoteSpan := ""
	for _, cp := range c.caps {
		if strings.Contains(cp.text, r1wBodyLeak) {
			quoteSpan = cp.span
			break
		}
	}
	last := c.caps[len(c.caps)-1]
	if quoteSpan == "" || last.span != quoteSpan || last.text != r1wAccessChangedText {
		t.Fatalf("quote caption span %q not replaced by %q; captions=%+v", quoteSpan, r1wAccessChangedText, c.caps)
	}
	if st := c.lastSrcState(); st != voiceproto.AnswerSourceAccessChanged || len(c.srcs[len(c.srcs)-1].Sources) != 0 || c.srcs[len(c.srcs)-1].UtteranceID != "u_r1w" {
		t.Fatalf("answer.source not withdrawn: %+v", c.srcs)
	}
	for _, raw := range c.rawAfter {
		for _, leak := range []string{r1wBodyLeak, "msg-r1w"} {
			if strings.Contains(raw, leak) {
				t.Fatalf("stale source detail %q after loss: %s", leak, raw)
			}
		}
	}
	if len(c.errs) != 0 {
		t.Fatalf("unexpected session.error: %+v", c.errs)
	}
}

// Ticker path: the recheck ticker alone stops the playback without any ack.
func TestVM12717R1Wire_TickerCancelsCitedRecallPlayback(t *testing.T) {
	p := &r1wProbe{}
	c := r1wStart(t, p, 20, 20*time.Millisecond)
	p.revoke()
	c.loss = true
	during := c.pump(300*time.Millisecond, nil) // ~15 ticks
	// After a cancel this is a late ack for the cancelled playback, which must
	// be consumed quietly; before the fix it refills credit.
	c.ack(int64(c.bin - 1))
	afterAck := c.pump(300*time.Millisecond, nil)
	t.Logf("OBSERVED ticker frames_before=%d frames_during_ticks=%d frames_after_late_ack=%d total=%d cancels=%d check_reply_access_after_loss=%d errors=%d state=%s",
		r1wCreditWindow, during, afterAck, c.bin, c.cancels(), p.callsSinceMark(), len(c.errs), c.lastSrcState())
	if during+afterAck != 0 {
		t.Fatalf("frames after loss = %d, want 0", during+afterAck)
	}
	if p.callsSinceMark() == 0 {
		t.Fatalf("ticker never re-authorized the cited sender")
	}
	c.assertWithdrawn(t)
}

// Ack path with the default 1 s revalidation interval and the production 15 s
// ticker: the first ack after the interval re-authorizes before credit refill.
func TestVM12717R1Wire_AckRevalidationBeforeRefill(t *testing.T) {
	p := &r1wProbe{}
	c := r1wStart(t, p, 20, 15*time.Second)
	p.revoke()
	c.loss = true
	time.Sleep(1100 * time.Millisecond) // > default revalidation interval (1 s)
	c.ack(int64(c.bin - 1))
	after := c.pump(400*time.Millisecond, nil)
	t.Logf("OBSERVED ack frames_after_loss=%d total=%d cancels=%d check_reply_access_after_loss=%d errors=%d state=%s",
		after, c.bin, c.cancels(), p.callsSinceMark(), len(c.errs), c.lastSrcState())
	if after != 0 {
		t.Fatalf("frames after loss = %d, want 0", after)
	}
	c.assertWithdrawn(t)
}

// Residual window measurement on the wire, shaped like the web client: it
// requests a 64-frame credit window and acks every 4 rendered frames (80 ms
// of 20 ms audio), under the production 15 s ticker and the default 1 s ack
// revalidation. Access is lost right after the first window.
func TestVM12717R1Wire_ResidualWindowWebClientCadence(t *testing.T) {
	const (
		frames = 250 // 5 s of 20 ms audio
		window = 64  // web PREFERRED_CREDIT_WINDOW_FRAMES
		batch  = 4   // web ackBatchSizeForWindow(64)
	)
	p := &r1wProbe{}
	c := r1wStartWindow(t, p, frames, 15*time.Second, window)
	lossAt := time.Now()
	p.revoke()
	c.loss = true
	after := 0
	cancelAfter := time.Duration(-1)
	for seq := int64(batch - 1); seq < frames && c.cancels() == 0; seq += batch {
		if seq >= int64(c.bin) {
			break
		}
		c.ack(seq)
		after += c.pump(batch*20*time.Millisecond, nil)
		if c.cancels() > 0 {
			cancelAfter = time.Since(lossAt).Round(time.Millisecond)
		}
	}
	t.Logf("OBSERVED residual window=%d batch=%d frames_after_loss=%d (%d ms audio) loss_to_cancel=%s (-1 = never) cancels=%d check_reply_access_after_loss=%d total=%d client_bytes_after_loss_frames=%d",
		window, batch, after, after*20, cancelAfter, c.cancels(), p.callsSinceMark(), c.bin, after)
	if c.cancels() != 1 {
		t.Fatalf("cancels = %d, want 1 within the revalidation interval", c.cancels())
	}
	// Bound: refill for one revalidation interval (1 s / 20 ms) plus one batch.
	if limit := 1000/20 + batch; after > limit {
		t.Fatalf("frames after loss = %d, exceeds bound %d", after, limit)
	}
	c.assertWithdrawn(t)
}

// Positive control: no loss, full delivery, no cancel, bounded checks.
func TestVM12717R1Wire_ControlNoLoss(t *testing.T) {
	p := &r1wProbe{}
	c := r1wStart(t, p, 20, 15*time.Second)
	p.mu.Lock()
	p.mark = p.accessCalls
	p.mu.Unlock()
	for i := 0; i < 5 && c.bin < 20; i++ {
		c.ack(int64(c.bin - 1))
		c.pump(200*time.Millisecond, nil)
	}
	t.Logf("OBSERVED control total=%d cancels=%d check_reply_access_during_playback=%d errors=%d state=%s",
		c.bin, c.cancels(), p.callsSinceMark(), len(c.errs), c.lastSrcState())
	if c.bin != 20 || c.cancels() != 0 || c.lastSrcState() != voiceproto.AnswerSourceVerified || len(c.errs) != 0 {
		t.Fatalf("control changed: total=%d cancels=%d state=%s errs=%+v", c.bin, c.cancels(), c.lastSrcState(), c.errs)
	}
	if n := p.callsSinceMark(); n > 1 {
		t.Fatalf("control made %d access checks in <1 s of playback, want <= 1", n)
	}
}
