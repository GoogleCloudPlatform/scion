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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/rand"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// queueHarness is a session with a recording provider that can hold planning.
type queueHarness struct {
	sess    *Session
	epoch   uint64
	mu      sync.Mutex
	plans   []string // utterance ids in planning order
	pcm     map[string][]byte
	hold    chan struct{} // when non-nil, planning blocks until closed
	planErr error         // when non-nil, planning fails with it
}

func newQueueHarness(t *testing.T, cfg SessionConfig, caps []string) *queueHarness {
	t.Helper()
	h := &queueHarness{pcm: map[string][]byte{}}
	prov := &stubProvider{
		planFn: func(ctx context.Context, req UtteranceRequest) (ProviderPlan, error) {
			h.mu.Lock()
			h.plans = append(h.plans, req.UtteranceID)
			h.pcm[req.UtteranceID] = append([]byte(nil), req.AudioPCM16...)
			hold := h.hold
			planErr := h.planErr
			h.mu.Unlock()
			if planErr != nil {
				return ProviderPlan{}, planErr
			}
			if hold != nil {
				select {
				case <-hold:
				case <-ctx.Done():
				}
			}
			return ProviderPlan{ToolCall: &ProviderToolCall{ProviderToolCallID: "c", RequestID: req.RequestID, TargetHint: "build-red", ProjectHint: "red", Body: "b"}}, nil
		},
		receiptFn: func(context.Context, string, ToolResultMessage) (SpokenResponse, error) {
			return SpokenResponse{Text: "sent", FrameCount: 2}, nil
		},
		synthFn: func(_ context.Context, _, _ string, format AudioFormat, n int) ([][]byte, error) {
			if n <= 0 {
				n = 1
			}
			out := make([][]byte, n)
			for i := range out {
				out[i] = make([]byte, format.BytesPerFrame())
			}
			return out, nil
		},
	}
	disp := NewSimDispatcher(defaultTestAgents())
	cfg.SessionID = "vs_queue"
	cfg.Clock = newFakeClock().Now
	h.sess = NewSession(prov, disp, cfg)
	h.sess.SetAutoTurnsAllowed(true)
	ready, err := h.sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), Capabilities: caps,
	})
	if err != nil {
		t.Fatalf("hello: %v", err)
	}
	h.epoch = ready.Epoch
	return h
}

func (h *queueHarness) capture(t *testing.T, utt string, stream uint32, tag byte, n int) {
	t.Helper()
	if err := h.sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: h.epoch, UtteranceID: utt, StreamID: stream,
		Trigger: TriggerToggle, Audio: DefaultAudioFormat(),
	}, "req_"+utt, ""); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := h.sess.HandleInputFrame(AudioFrame{
		Version: ProtocolVersion, Kind: FrameKindInput, StreamID: stream, Epoch: h.epoch,
		Sequence: 0, Payload: bytes.Repeat([]byte{tag}, n),
	}); err != nil {
		t.Fatalf("frame: %v", err)
	}
}

func (h *queueHarness) endMsg(utt string, stream uint32, d InputDisposition, r InputEndReason) InputEndMessage {
	return InputEndMessage{V: ProtocolVersion, Type: TypeInputEnd, Epoch: h.epoch, UtteranceID: utt, StreamID: stream, Disposition: d, Reason: r}
}

func (h *queueHarness) commit(t *testing.T, utt string, stream uint32) AdmitResult {
	t.Helper()
	res, err := h.sess.AdmitCommit(context.Background(), h.endMsg(utt, stream, InputDispositionCommit, InputEndEOF))
	if err != nil {
		t.Fatalf("AdmitCommit(%s): %v", utt, err)
	}
	return res
}

func TestTurnQueue_CoalescedWakeupsNeverStrandAdmittedTurns(t *testing.T) {
	const iterations = 250
	const turns = 5
	for it := 0; it < iterations; it++ {
		h := newQueueHarness(t, SessionConfig{MaxQueuedTurns: turns}, []string{CapabilityAutoTurns})
		// Saturate the wake channel so every admit's signal coalesces.
		h.sess.turnNotify <- struct{}{}

		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			ready := h.sess.TurnReady()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ready:
					h.sess.RunQueuedTurns(ctx, nil, nil)
				}
			}
		}()

		rng := rand.New(rand.NewSource(int64(it)))
		for i := 0; i < turns; i++ {
			utt := string(rune('a' + i))
			h.capture(t, utt, uint32(i+1), byte(i+1), 8)
			if r := h.commit(t, utt, uint32(i+1)); r.Outcome != AdmitAdmitted {
				// Queue may momentarily hold turns; wait for the runner and retry.
				for r.Outcome == AdmitRejectedBusy {
					runtime.Gosched()
					h.capture(t, utt, uint32(i+1), byte(i+1), 8)
					r = h.commit(t, utt, uint32(i+1))
				}
			}
			if rng.Intn(3) == 0 {
				runtime.Gosched()
			}
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			h.mu.Lock()
			n := len(h.plans)
			h.mu.Unlock()
			if n == turns && h.sess.QueuedTurnCount() == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("iteration %d: %d/%d turns ran, queue=%d (stranded)", it, n, turns, h.sess.QueuedTurnCount())
			}
			runtime.Gosched()
		}
		cancel()
		wg.Wait()
		if b := h.sess.QueuedTurnBytes(); b != 0 {
			t.Fatalf("iteration %d: queued bytes = %d, want 0", it, b)
		}
		for i := 0; i < turns; i++ {
			if h.plans[i] != string(rune('a'+i)) {
				t.Fatalf("iteration %d: plan order %v", it, h.plans)
			}
		}
	}
}

func TestTurnQueue_ReusedIdOfCompletedCommitIsJudgedByAdmittedKeys(t *testing.T) {
	h := newQueueHarness(t, SessionConfig{}, []string{CapabilityAutoTurns})
	// First commit completes inline.
	h.capture(t, "u1", 1, 0x11, 8)
	if err := h.sess.HandleInputEnd(context.Background(), h.endMsg("u1", 1, InputDispositionCommit, InputEndEOF)); err != nil {
		t.Fatalf("HandleInputEnd: %v", err)
	}
	// A new capture that reuses the same ids: its end matches an admitted key,
	// so it is a duplicate; the open capture is left untouched.
	h.capture(t, "u1", 1, 0x22, 8)
	res := h.commit(t, "u1", 1)
	if res.Outcome != AdmitDuplicateIgnored {
		t.Fatalf("outcome = %s, want duplicate_ignored", res.Outcome)
	}
	if !h.sess.MatchesActiveInput("u1", 1) {
		t.Fatal("duplicate end must not consume the open capture")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.plans) != 1 {
		t.Fatalf("plans = %v, want 1", h.plans)
	}
}

func TestTurnQueue_ActiveCaptureWithUnseenIdsIsAdmittedNotDuplicate(t *testing.T) {
	h := newQueueHarness(t, SessionConfig{}, []string{CapabilityAutoTurns})
	h.capture(t, "fresh", 3, 0x33, 8)
	if r := h.commit(t, "fresh", 3); r.Outcome != AdmitAdmitted {
		t.Fatalf("outcome = %s, want admitted", r.Outcome)
	}
	if h.sess.HasActiveInput() {
		t.Fatal("admitted turn left active input behind")
	}
}

func TestTurnQueue_StaleEndLeavesQueueAndCaptureUntouched(t *testing.T) {
	h := newQueueHarness(t, SessionConfig{MaxQueuedTurns: 3}, []string{CapabilityAutoTurns})
	h.capture(t, "u1", 1, 0x11, 8)
	h.commit(t, "u1", 1)
	h.capture(t, "u2", 2, 0x22, 8)
	_, err := h.sess.AdmitCommit(context.Background(), h.endMsg("ghost", 9, InputDispositionCommit, InputEndEOF))
	if !IsUnmatchedInputEnd(err) {
		t.Fatalf("err = %v, want unmatched", err)
	}
	if h.sess.QueuedTurnCount() != 1 || !h.sess.MatchesActiveInput("u2", 2) {
		t.Fatal("stale end changed queue or open capture")
	}
}

func TestTurnQueue_RejectedTurnPCMIsZeroedAndNeverCounted(t *testing.T) {
	h := newQueueHarness(t, SessionConfig{MaxQueuedTurns: 1}, []string{CapabilityAutoTurns})
	h.capture(t, "u1", 1, 0x11, 8)
	h.commit(t, "u1", 1)
	h.capture(t, "u2", 2, 0x22, 8)
	h.sess.mu.Lock()
	buf := h.sess.activeInput.AudioBuf
	h.sess.mu.Unlock()
	if r := h.commit(t, "u2", 2); r.Outcome != AdmitRejectedBusy || r.RequestID != "req_u2" {
		t.Fatalf("result = %+v, want rejected_busy with request id", r)
	}
	if !bytes.Equal(buf, make([]byte, len(buf))) {
		t.Fatal("rejected PCM was not zeroed")
	}
	if h.sess.QueuedTurnBytes() != 8 {
		t.Fatalf("queued bytes = %d, want only the admitted turn", h.sess.QueuedTurnBytes())
	}
}

func TestTurnQueue_TeardownZeroesQueuedPCMAndStartsCleanOnReconnect(t *testing.T) {
	for name, tear := range map[string]func(*Session){
		"disconnect": func(s *Session) { s.Disconnect() },
		"close":      func(s *Session) { s.Close() },
		"client_close": func(s *Session) {
			_ = s.HandleClose(SessionCloseMessage{V: ProtocolVersion, Type: TypeSessionClose, Epoch: 1, Code: CloseCodeClientExit})
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newQueueHarness(t, SessionConfig{}, []string{CapabilityAutoTurns})
			h.capture(t, "u1", 1, 0x11, 8)
			h.commit(t, "u1", 1)
			h.sess.mu.Lock()
			pcm := h.sess.turnQueue[0].PCM
			h.sess.mu.Unlock()
			tear(h.sess)
			if !bytes.Equal(pcm, make([]byte, len(pcm))) {
				t.Fatal("queued PCM not zeroed on teardown")
			}
			if h.sess.QueuedTurnCount() != 0 || h.sess.QueuedTurnBytes() != 0 {
				t.Fatal("queue not cleared")
			}
		})
	}
}

func TestTurnQueue_IdleTimeoutCountsQueuedTurnsAsInterrupted(t *testing.T) {
	clk := newFakeClock()
	h := newQueueHarness(t, SessionConfig{IdleTimeout: 5 * time.Second}, []string{CapabilityAutoTurns})
	h.sess.clock = clk.Now
	h.sess.lastActivity = clk.Now()
	h.capture(t, "u1", 1, 0x11, 8)
	h.commit(t, "u1", 1)
	clk.Advance(6 * time.Second)
	out := h.sess.CheckIdleTimeoutOutcome()
	if !out.TimedOut || !out.InterruptedInFlightTurn || h.sess.QueuedTurnCount() != 0 {
		t.Fatalf("outcome = %+v queue=%d", out, h.sess.QueuedTurnCount())
	}
}

func TestTurnQueue_ExecGateDenialDropsTurnWithoutPlanningAndEmitsCorrelatedError(t *testing.T) {
	h := newQueueHarness(t, SessionConfig{}, []string{CapabilityAutoTurns})
	h.capture(t, "u1", 1, 0x11, 8)
	h.commit(t, "u1", 1)
	var gotErr error
	h.sess.RunQueuedTurns(context.Background(), func(context.Context, *CommittedTurn) error { return context.DeadlineExceeded }, func(_ *CommittedTurn, err error) { gotErr = err })
	if gotErr == nil || !strings.Contains(gotErr.Error(), ErrTurnNotExecuted.Error()) {
		t.Fatalf("err = %v, want turn-not-executed", gotErr)
	}
	h.mu.Lock()
	n := len(h.plans)
	h.mu.Unlock()
	if n != 0 {
		t.Fatalf("plans = %d, want 0", n)
	}
	var found bool
	for _, m := range h.sess.OutboundMessages() {
		if e, ok := m.(SessionErrorMessage); ok && e.Stage == ErrorStageTurnNotExecuted {
			found = e.UtteranceID == "u1" && e.RequestID == "req_u1"
		}
	}
	if !found {
		t.Fatal("no correlated turn_not_executed error emitted")
	}
}

func TestTurnQueue_GateDenialAfterPlanningNeverDispatches(t *testing.T) {
	h := newQueueHarness(t, SessionConfig{}, []string{CapabilityAutoTurns})
	h.capture(t, "u1", 1, 0x11, 8)
	h.commit(t, "u1", 1)
	calls := 0
	h.sess.RunQueuedTurns(context.Background(), func(context.Context, *CommittedTurn) error {
		calls++
		if calls == 2 {
			return context.Canceled
		}
		return nil
	}, nil)
	if calls != 2 {
		t.Fatalf("gate calls = %d, want before planning and before dispatch", calls)
	}
	for _, m := range h.sess.OutboundMessages() {
		if _, ok := m.(ToolResultMessage); ok {
			t.Fatal("tool.result emitted for a turn denied before dispatch")
		}
	}
}

// receipt suppression ---------------------------------------------------------

type receiptSuppressHarness struct {
	*queueHarness
	onReceipt func()
}

func newReceiptSuppressHarness(t *testing.T) *receiptSuppressHarness {
	t.Helper()
	r := &receiptSuppressHarness{}
	r.queueHarness = newQueueHarness(t, SessionConfig{MaxQueuedTurns: 3}, []string{CapabilityAutoTurns})
	r.sess.provider.(*stubProvider).receiptFn = func(context.Context, string, ToolResultMessage) (SpokenResponse, error) {
		if r.onReceipt != nil {
			r.onReceipt()
		}
		return SpokenResponse{Text: "Sent it.", FrameCount: 2}, nil
	}
	r.sess.feedCorrelation = true
	return r
}

func (r *receiptSuppressHarness) run(t *testing.T) {
	t.Helper()
	r.sess.RunQueuedTurns(context.Background(), nil, nil)
}

func (r *receiptSuppressHarness) assertTextOnly(t *testing.T, utt string) {
	t.Helper()
	var order []string
	for _, m := range r.sess.OutboundMessages() {
		switch v := m.(type) {
		case ToolResultMessage:
			order = append(order, "tool.result")
		case PlaybackStartMessage:
			t.Fatalf("spoken playback %s started when speech must be suppressed", v.Kind)
		case CaptionUpdateMessage:
			if v.Text == "Sent it." && v.UtteranceID == utt {
				order = append(order, "caption")
			}
		}
	}
	if len(order) < 2 || order[0] != "tool.result" || order[len(order)-1] != "caption" {
		t.Fatalf("outbound order = %v, want tool.result first then the text receipt", order)
	}
	if len(r.sess.OutboundFrames()) != 0 {
		t.Fatal("audio frames emitted")
	}
	if r.sess.inFlightReceiptRequest != "" {
		t.Fatalf("inFlightReceiptRequest = %q, want cleared", r.sess.inFlightReceiptRequest)
	}
}

func TestSuppressedReceipt_UserSpeakingGetsTextOnlyAndNoStuckState(t *testing.T) {
	r := newReceiptSuppressHarness(t)
	r.capture(t, "u1", 1, 0x11, 8)
	r.commit(t, "u1", 1)
	r.onReceipt = func() {
		// User begins speaking while the receipt is produced (no lock held).
		r.capture(t, "u2", 2, 0x22, 8)
	}
	r.run(t)
	r.assertTextOnly(t, "u1")
}

func TestSuppressedReceipt_LaterTurnQueuedGetsTextOnly(t *testing.T) {
	r := newReceiptSuppressHarness(t)
	r.capture(t, "u1", 1, 0x11, 8)
	r.commit(t, "u1", 1)
	r.onReceipt = func() {
		r.onReceipt = nil
		r.capture(t, "u2", 2, 0x22, 8)
		r.commit(t, "u2", 2)
	}
	r.run(t)
	// Turn 1's receipt was suppressed; turn 2 then ran.
	r.mu.Lock()
	plans := append([]string(nil), r.plans...)
	r.mu.Unlock()
	if len(plans) != 2 {
		t.Fatalf("plans = %v, want both turns", plans)
	}
	var captionU1 bool
	for _, m := range r.sess.OutboundMessages() {
		if c, ok := m.(CaptionUpdateMessage); ok && c.Text == "Sent it." && c.UtteranceID == "u1" {
			captionU1 = true
		}
	}
	if !captionU1 {
		t.Fatal("no text receipt for the turn that finished with another turn queued behind it")
	}
}

func TestSuppressedReceipt_AwayKeepsToolResultAndTextAndLinkedReplyStaysPending(t *testing.T) {
	r := newReceiptSuppressHarness(t)
	r.capture(t, "u1", 1, 0x11, 8)
	r.commit(t, "u1", 1)
	r.onReceipt = func() {
		_ = r.sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: r.epoch, Presence: PresenceAway,
		})
		_ = r.sess.DeliverDelayedReply(context.Background(), IncomingReply{
			MessageID: "m_pending", Sender: "build-red", Project: "red", Summary: "Done", FrameCount: 4,
		})
	}
	r.run(t)
	r.assertTextOnly(t, "u1")
	if ids := r.sess.PendingReplyIDs(); len(ids) != 1 || ids[0] != "m_pending" {
		t.Fatalf("pending replies = %v, want the linked reply still pending", ids)
	}
	// Returning with output allowed lets the pending reply play.
	_ = r.sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: r.epoch, Presence: PresenceActive,
	})
	rec, ok := r.sess.Reply("m_pending")
	if !ok || rec.Dismissed {
		t.Fatalf("reply record lost: %+v", rec)
	}
}

func TestPresenceAway_DoesNotCancelRunningTurnContext(t *testing.T) {
	h := newQueueHarness(t, SessionConfig{}, []string{CapabilityAutoTurns})
	h.hold = make(chan struct{})
	h.capture(t, "u1", 1, 0x11, 8)
	h.commit(t, "u1", 1)
	done := make(chan struct{})
	go func() { h.sess.RunQueuedTurns(context.Background(), nil, nil); close(done) }()
	for {
		h.mu.Lock()
		n := len(h.plans)
		h.mu.Unlock()
		if n == 1 {
			break
		}
		runtime.Gosched()
	}
	_ = h.sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: h.epoch, Presence: PresenceAway,
	})
	h.sess.mu.Lock()
	running := h.sess.inFlightCancel != nil && h.sess.inFlightTurnID != 0
	h.sess.mu.Unlock()
	if !running {
		t.Fatal("presence away cancelled the running committed turn")
	}
	close(h.hold)
	<-done
	var gotResult bool
	for _, m := range h.sess.OutboundMessages() {
		if tr, ok := m.(ToolResultMessage); ok {
			gotResult = tr.Outcome == ToolOutcomeAccepted
		}
	}
	if !gotResult {
		t.Fatal("committed turn did not deliver its tool.result after away")
	}
}

// protocol additions ---------------------------------------------------------

func TestProtocol_CapabilityFieldsRoundTripAndStayOptional(t *testing.T) {
	hello := `{"v":1,"type":"session.hello","client_kind":"web","audio":{"encoding":"pcm16","sample_rate_hz":24000,"channels":1,"frame_duration_ms":20},"capabilities":["auto_turns"]}`
	m, err := UnmarshalMessage([]byte(hello))
	if err != nil {
		t.Fatalf("hello with capabilities: %v", err)
	}
	if !m.(SessionHelloMessage).HasCapability(CapabilityAutoTurns) {
		t.Fatal("capability not decoded")
	}
	noCaps := SessionHelloMessage{V: 1, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat()}
	data, err := MarshalMessage(noCaps)
	if err != nil || strings.Contains(string(data), "capabilities") {
		t.Fatalf("hello without capabilities must omit the field: %s %v", data, err)
	}
	for _, bad := range []string{
		`"capabilities":[""]`,
		`"capabilities":["` + strings.Repeat("x", MaxCapabilityLen+1) + `"]`,
		`"capabilities":[` + strings.TrimSuffix(strings.Repeat(`"c",`, MaxHelloCapabilities+1), ",") + `]`,
	} {
		raw := strings.Replace(hello, `"capabilities":["auto_turns"]`, bad, 1)
		if _, err := UnmarshalMessage([]byte(raw)); err == nil {
			t.Fatalf("hello accepted invalid %s", bad)
		}
	}
	ready := SessionReadyMessage{V: 1, Type: TypeSessionReady, SessionID: "s", Epoch: 1, Audio: DefaultAudioFormat(), CreditWindowFrames: 12, IdleTimeoutMs: 60000}
	data, _ = MarshalMessage(ready)
	if strings.Contains(string(data), "auto_turns") {
		t.Fatalf("ready must omit auto_turns when not granted: %s", data)
	}
	ready.AutoTurns = true
	data, _ = MarshalMessage(ready)
	if !strings.Contains(string(data), `"auto_turns":true`) {
		t.Fatalf("ready missing auto_turns: %s", data)
	}
	errMsg := SessionErrorMessage{V: 1, Type: TypeSessionError, Code: ErrCodeProviderError, Message: "x"}
	data, _ = MarshalMessage(errMsg)
	var probe map[string]any
	_ = json.Unmarshal(data, &probe)
	if _, has := probe["utterance_id"]; has {
		t.Fatalf("error must omit utterance_id by default: %s", data)
	}
	errMsg.UtteranceID = "u1"
	data, _ = MarshalMessage(errMsg)
	if !strings.Contains(string(data), `"utterance_id":"u1"`) {
		t.Fatalf("error missing utterance_id: %s", data)
	}
}

func TestSessionHello_CapabilityGrantedOnlyWhenAllowedAndRequested(t *testing.T) {
	for _, tc := range []struct {
		allowed bool
		caps    []string
		want    bool
	}{{false, []string{CapabilityAutoTurns}, false}, {true, nil, false}, {true, []string{CapabilityAutoTurns}, true}} {
		s := NewSession(NewSimProvider(), NewSimDispatcher(nil), SessionConfig{SessionID: "s"})
		s.SetAutoTurnsAllowed(tc.allowed)
		ready, err := s.HandleHello(context.Background(), SessionHelloMessage{
			V: 1, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), Capabilities: tc.caps,
		})
		if err != nil || ready.AutoTurns != tc.want || s.AutoTurnsNegotiated() != tc.want {
			t.Fatalf("allowed=%v caps=%v: ready=%v err=%v, want %v", tc.allowed, tc.caps, ready.AutoTurns, err, tc.want)
		}
	}
}

func TestTurnQueue_StageErrorOfRunningTurnCarriesUtteranceOnlyWhenNegotiated(t *testing.T) {
	for _, tc := range []struct {
		name string
		caps []string
		want string
	}{
		{"negotiated", []string{CapabilityAutoTurns}, "u1"},
		{"legacy", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newQueueHarness(t, SessionConfig{}, tc.caps)
			h.planErr = errors.New("provider down")
			h.capture(t, "u1", 1, 0x11, 8)
			h.commit(t, "u1", 1)
			h.sess.RunQueuedTurns(context.Background(), nil, func(*CommittedTurn, error) {})
			var seen bool
			for _, m := range h.sess.OutboundMessages() {
				if e, ok := m.(SessionErrorMessage); ok && e.Stage == ErrorStagePlanning {
					seen = true
					if e.UtteranceID != tc.want {
						t.Fatalf("utterance_id = %q, want %q", e.UtteranceID, tc.want)
					}
				}
			}
			if !seen {
				t.Fatal("no planning stage error emitted")
			}
		})
	}
}
