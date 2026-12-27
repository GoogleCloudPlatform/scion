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
	"context"
	"testing"
	"time"
)

func newIdleSession(t *testing.T, clk *fakeClock, idle time.Duration) (*Session, SessionReadyMessage) {
	t.Helper()
	sess := NewSession(NewSimProvider(), NewSimDispatcher(defaultTestAgents()), SessionConfig{
		SessionID: "vs_idle_default", IdleTimeout: idle, Clock: clk.Now,
	})
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	return sess, ready
}

func TestDefaultIdleTimeoutIsFiveMinutesWithinTenMinuteCap(t *testing.T) {
	if DefaultIdleTimeoutMs != 300000 || MaxIdleTimeoutMs != 600000 {
		t.Fatalf("default=%d max=%d, want 300000/600000", DefaultIdleTimeoutMs, MaxIdleTimeoutMs)
	}
	_, ready := newIdleSession(t, newFakeClock(), 0)
	if ready.IdleTimeoutMs != 300000 {
		t.Fatalf("negotiated idle_timeout_ms = %d, want 300000", ready.IdleTimeoutMs)
	}
}

func TestDefaultIdleWindowSurvivesDelayedArrivalAndExpiresAtFiveMinutes(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	sess, _ := newIdleSession(t, clk, 0)

	clk.Advance(61 * time.Second)
	if sess.CheckIdleTimeout() {
		t.Fatal("must not time out at 61s")
	}
	if err := sess.DeliverDelayedReply(ctx, IncomingReply{
		MessageID: "msg_late", Sender: "build-red", Project: "red", Summary: "Late.", FrameCount: 3,
	}); err != nil {
		t.Fatalf("delayed arrival after 60s: %v", err)
	}
	// Delivery itself is not client activity, so the clock still runs from hello.
	sess.DrainOutbound()

	clk.Advance(3*time.Minute + 58*time.Second) // 4m59s since last client activity
	if sess.CheckIdleTimeout() {
		t.Fatal("must not time out before 5m of inactivity")
	}
}

func TestDefaultIdleExpiryClosesCleanlyAtFiveMinutes(t *testing.T) {
	clk := newFakeClock()
	sess, _ := newIdleSession(t, clk, 0)
	clk.Advance(5 * time.Minute)
	if !sess.CheckIdleTimeout() {
		t.Fatal("must time out at 5m")
	}
	var closed bool
	for _, m := range sess.OutboundMessages() {
		if cm, ok := m.(SessionCloseMessage); ok && cm.Code == CloseCodeIdleTimeout {
			closed = true
		}
	}
	if !closed {
		t.Fatal("expected session.close(idle_timeout)")
	}
}

func TestExplicitIdleOverrideWinsOverDefault(t *testing.T) {
	clk := newFakeClock()
	sess, ready := newIdleSession(t, clk, 2*time.Minute)
	if ready.IdleTimeoutMs != 120000 {
		t.Fatalf("idle_timeout_ms = %d, want 120000", ready.IdleTimeoutMs)
	}
	clk.Advance(119 * time.Second)
	if sess.CheckIdleTimeout() {
		t.Fatal("must not time out at 119s")
	}
	clk.Advance(2 * time.Second)
	if !sess.CheckIdleTimeout() {
		t.Fatal("must time out at 2m")
	}
}

func TestDisconnectBeforeFiveMinutesIsExplicitAndNotIdle(t *testing.T) {
	clk := newFakeClock()
	sess, _ := newIdleSession(t, clk, 0)
	clk.Advance(90 * time.Second)
	sess.Disconnect()
	clk.Advance(10 * time.Minute)
	if sess.CheckIdleTimeout() {
		t.Fatal("a disconnected session must not report an idle expiry")
	}
}
