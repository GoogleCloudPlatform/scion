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
