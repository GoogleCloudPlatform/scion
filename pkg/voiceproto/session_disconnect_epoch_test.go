package voiceproto

import (
	"context"
	"testing"
)

// A superseded connection's late teardown must not disconnect a successor that
// already completed session.hello, but must disconnect while it is current.
func TestSession_DisconnectIfEpoch(t *testing.T) {
	sess, _, ready, _ := newVisibleAnswerTestSession(t, NewSimProvider(), true)

	if !sess.DisconnectIfEpoch(ready.Epoch) {
		t.Fatalf("DisconnectIfEpoch(current epoch %d) = false, want true", ready.Epoch)
	}

	ready2, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V:          ProtocolVersion,
		Type:       TypeSessionHello,
		ClientKind: ClientKindWeb,
		Audio:      DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("reconnect HandleHello: %v", err)
	}
	if ready2.Epoch == ready.Epoch {
		t.Fatalf("epoch did not advance: %d", ready2.Epoch)
	}

	// Late teardown of the first connection.
	if sess.DisconnectIfEpoch(ready.Epoch) {
		t.Fatalf("DisconnectIfEpoch(stale epoch %d) = true, want false", ready.Epoch)
	}
	sess.mu.Lock()
	connected := sess.connected
	sess.mu.Unlock()
	if !connected {
		t.Fatal("stale-epoch teardown disconnected the successor connection")
	}
}

// A superseded connection's flush path must not drain outbound items queued
// after a successor connection completed session.hello and advanced the epoch.
func TestSession_DrainOutboundOrderedIfEpoch(t *testing.T) {
	sess, _, ready, _ := newVisibleAnswerTestSession(t, NewSimProvider(), true)

	// Reconnect advances the epoch and queues epoch 2's session.ready.
	ready2, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V:          ProtocolVersion,
		Type:       TypeSessionHello,
		ClientKind: ClientKindWeb,
		Audio:      DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("reconnect HandleHello: %v", err)
	}

	if items, ok := sess.DrainOutboundOrderedIfEpoch(ready.Epoch); ok || len(items) != 0 {
		t.Fatalf("DrainOutboundOrderedIfEpoch(stale %d) = (%d items, %v), want (0, false)", ready.Epoch, len(items), ok)
	}

	items, ok := sess.DrainOutboundOrderedIfEpoch(ready2.Epoch)
	if !ok || len(items) == 0 {
		t.Fatalf("DrainOutboundOrderedIfEpoch(current %d) = (%d items, %v), want (>0, true)", ready2.Epoch, len(items), ok)
	}
	if sr, isReady := items[0].Message.(SessionReadyMessage); !isReady || sr.Epoch != ready2.Epoch {
		t.Fatalf("first item = %T (%+v), want SessionReadyMessage with epoch %d", items[0].Message, items[0].Message, ready2.Epoch)
	}
}

// A superseded connection's turn worker waking on TurnReady must not run a
// successor epoch's turn and must re-signal TurnReady so the successor drains it.
func TestSession_RunQueuedTurnsIfEpoch(t *testing.T) {
	sess, _, ready1, _ := newVisibleAnswerTestSession(t, NewSimProvider(), true)

	ready2, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V:          ProtocolVersion,
		Type:       TypeSessionHello,
		ClientKind: ClientKindWeb,
		Audio:      DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("reconnect HandleHello: %v", err)
	}
	sess.DrainOutboundOrdered()

	if err := sess.HandleInputStart(InputStartMessage{
		V:           ProtocolVersion,
		Type:        TypeInputStart,
		Epoch:       ready2.Epoch,
		UtteranceID: "utt_epoch_fence",
		StreamID:    1,
		Trigger:     TriggerPTT,
		Audio:       DefaultAudioFormat(),
	}, "req_epoch_fence", "hello"); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}
	res, err := sess.AdmitCommit(context.Background(), InputEndMessage{
		V:           ProtocolVersion,
		Type:        TypeInputEnd,
		Epoch:       ready2.Epoch,
		UtteranceID: "utt_epoch_fence",
		StreamID:    1,
		Disposition: InputDispositionCommit,
		Reason:      InputEndRelease,
	})
	if err != nil || res.Outcome != AdmitAdmitted {
		t.Fatalf("AdmitCommit = %+v, %v", res, err)
	}

	// Simulate the superseded connection's worker winning the select on TurnReady.
	select {
	case <-sess.TurnReady():
	default:
		t.Fatal("expected TurnReady to be signaled after AdmitCommit")
	}
	staleRan := 0
	if sess.RunQueuedTurnsIfEpoch(context.Background(), ready1.Epoch, nil, func(*CommittedTurn, error) { staleRan++ }) {
		t.Fatalf("RunQueuedTurnsIfEpoch(stale %d) = true, want false", ready1.Epoch)
	}
	if staleRan != 0 {
		t.Fatalf("stale runner executed %d turns, want 0", staleRan)
	}

	// TurnReady must have been re-signaled so the successor worker wakes up.
	select {
	case <-sess.TurnReady():
	default:
		t.Fatal("expected TurnReady to be re-signaled after stale epoch rejection")
	}
	currentRan := 0
	if !sess.RunQueuedTurnsIfEpoch(context.Background(), ready2.Epoch, nil, func(*CommittedTurn, error) { currentRan++ }) {
		t.Fatalf("RunQueuedTurnsIfEpoch(current %d) = false, want true", ready2.Epoch)
	}
	if currentRan != 1 {
		t.Fatalf("current runner executed %d turns, want 1", currentRan)
	}
}
